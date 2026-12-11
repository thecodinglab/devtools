package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/tools"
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
	if _, err := cl.HelloTool(ctx, "x"); code(err) != wire.CodeCredential {
		t.Fatalf("a tool's hello with a wrong credential = %v", err)
	}
	cl.Close()

	cl, _ = wire.Dial(ctx, h.Socket())
	if err := cl.Call(ctx, wire.Hello{Version: wire.Version, Role: wire.RoleView, Credential: "x"}, nil); code(err) != proto.CodeInvalid {
		t.Fatalf("a view's hello with a credential = %v", err)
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

func TestAiSwitchOverTheEndpointSwitchesTheHarness(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	code := func(err error) string {
		var we *wire.Error
		if errors.As(err, &we) {
			return we.Code
		}
		return fmt.Sprint(err)
	}
	cl := dial(t, h)
	if err := cl.Watch(ctx); err != nil {
		t.Fatal(err)
	}

	// What cannot be switched to, each with its code.
	if err := cl.Switch(ctx, conv.SwitchTo{Harness: harness.Claude}); code(err) != wire.CodeSameHarness {
		t.Fatalf("a switch to the harness that runs = %v", err)
	}
	if err := cl.Switch(ctx, conv.SwitchTo{Harness: "gemini"}); code(err) != wire.CodeNoHarness {
		t.Fatalf("a switch to no harness = %v", err)
	}
	// A switch while another waits for the running turn.
	ref, err := cl.Send(ctx, harness.Input{Text: "long"})
	if err != nil {
		t.Fatal(err)
	}
	claude := f.claude.Started()[0]
	claude.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnStarted}})
	remoteUntil(t, cl, "working", func(ev conv.Event) bool { return ev.Kind == conv.KindStatus && ev.Status == conv.Working })
	waiting := dial(t, h)
	done := make(chan error, 1)
	go func() { done <- waiting.Switch(ctx, conv.SwitchTo{Harness: harness.Codex, Model: "gpt-6-luna"}) }()
	waitFor(t, "the switch to wait", func() bool {
		busy := false
		h.do(ctx, func() { busy = h.sw != nil })
		return busy
	})
	if err := cl.Switch(ctx, conv.SwitchTo{Harness: harness.Codex}); code(err) != wire.CodeSwitching {
		t.Fatalf("a switch while another runs = %v", err)
	}

	// The turn ends; the switch answers ok once codex runs, and a watcher
	// sees where the new segment begins.
	claude.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnEnded, Status: harness.TurnOK}})
	if err := <-done; err != nil {
		t.Fatalf("ai.switch = %v", err)
	}
	ev := remoteUntil(t, cl, "the segment", func(ev conv.Event) bool { return ev.Kind == conv.KindSegment })
	if ev.Segment == nil || ev.Segment.Harness != harness.Codex || ev.Segment.Model != "gpt-6-luna" {
		t.Fatalf("the segment event says %+v", ev.Segment)
	}
	if o := f.codex.Options(); len(o) != 1 || o[0].Model != "gpt-6-luna" {
		t.Fatalf("codex started with %+v", o)
	}
	st, err := cl.State(ctx)
	if err != nil || st.State.Harness != harness.Codex || len(st.State.Segments) != 2 {
		t.Fatalf("the state after the switch is on %s with the segments %+v (%v)", st.State.Harness, st.State.Segments, err)
	}
	w, err := dial(t, h).Hello(ctx)
	if code(err) != wire.CodeHello { // dial said hello already
		t.Fatalf("a second hello = %+v, %v", w, err)
	}
	fresh, err := wire.Dial(ctx, h.Socket())
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	if w, err := fresh.Hello(ctx); err != nil || w.Harness != harness.Codex {
		t.Fatalf("the welcome after the switch = %+v, %v", w, err)
	}
}

// credentialOf returns the credential the last start of d gave the
// devtools MCP server.
func credentialOf(t *testing.T, d *harness.FakeDriver) string {
	t.Helper()
	o := lastOptions(t, d)
	if len(o.MCP) != 1 || o.MCP[0].Env[wire.EnvCred] == "" {
		t.Fatalf("%s got no devtools MCP server with a credential: %+v", d.Harness, o.MCP)
	}
	return o.MCP[0].Env[wire.EnvCred]
}

// toolHello dials h and says hello as a tool with cred; the connection is
// closed when the test ends.
func toolHello(t *testing.T, h *Host, cred string) (*wire.Client, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cl, err := wire.Dial(ctx, h.Socket())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cl.Close() })
	_, err = cl.HelloTool(ctx, cred)
	return cl, err
}

// codeOf is the code of a wire error, the error's text otherwise.
func codeOf(err error) string {
	var we *wire.Error
	if errors.As(err, &we) {
		return we.Code
	}
	if err == nil {
		return "no error"
	}
	return err.Error()
}

// fakeTools is a ToolRunner that records its calls and answers with run.
type fakeTools struct {
	mu    sync.Mutex
	calls []fakeToolCall
	run   func(ctx context.Context, name string) (tools.Result, error)
}

type fakeToolCall struct {
	caller tools.Caller
	name   string
	args   string
}

func (f *fakeTools) Run(ctx context.Context, c tools.Caller, name string, args json.RawMessage) (tools.Result, error) {
	f.mu.Lock()
	f.calls = append(f.calls, fakeToolCall{c, name, string(args)})
	f.mu.Unlock()
	return f.run(ctx, name)
}

func (f *fakeTools) recorded() []fakeToolCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func TestAToolHelloWithAWrongCredentialIsRefused(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	cred := credentialOf(t, f.claude)
	wrong := []byte(cred)
	wrong[0] ^= 1
	for _, c := range []string{"", "x", string(wrong), cred + "A"} {
		if _, err := toolHello(t, h, c); codeOf(err) != wire.CodeCredential {
			t.Fatalf("a tool's hello with the credential %q = %v", c, err)
		}
	}
	cl, err := toolHello(t, h, cred)
	if err != nil {
		t.Fatalf("a tool's hello with the credential of the harness = %v", err)
	}
	// A tool's connection runs tools and nothing else.
	ctx := context.Background()
	if _, err := cl.State(ctx); codeOf(err) != proto.CodeUnsupported {
		t.Fatalf("ai.state on a tool's connection = %v", err)
	}
	if _, err := cl.Send(ctx, harness.Input{Text: "x"}); codeOf(err) != proto.CodeUnsupported {
		t.Fatalf("ai.send on a tool's connection = %v", err)
	}
}

func TestTheCredentialOfTheHarnessBeforeASwitchIsRefused(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	before := credentialOf(t, f.claude)
	switchTo(t, h, conv.SwitchTo{Harness: harness.Codex})
	after := credentialOf(t, f.codex)
	if _, err := toolHello(t, h, before); codeOf(err) != wire.CodeCredential {
		t.Fatalf("the credential of claude after the switch to codex = %v", err)
	}
	if _, err := toolHello(t, h, after); err != nil {
		t.Fatalf("the credential of codex after the switch = %v", err)
	}
	switchTo(t, h, conv.SwitchTo{Harness: harness.Claude})
	if _, err := toolHello(t, h, after); codeOf(err) != wire.CodeCredential {
		t.Fatalf("the credential of codex after the switch back = %v", err)
	}
	if again := credentialOf(t, f.claude); again == before {
		t.Fatal("claude got its old credential again")
	} else if _, err := toolHello(t, h, again); err != nil {
		t.Fatalf("the credential of the new claude = %v", err)
	}
}

func TestAToolConnectionKeptOpenAcrossASwitchRunsNoMoreCalls(t *testing.T) {
	// The connection of claude's MCP process said hello while claude ran
	// the conversation; after the switch to codex it may still be open,
	// and its calls are refused as its hello would be now.
	f := newFakes()
	o := options(t, f)
	ft := &fakeTools{run: func(ctx context.Context, name string) (tools.Result, error) {
		return tools.Result{Text: "ran"}, nil
	}}
	o.Tools = ft
	h := start(t, o)
	cl, err := toolHello(t, h, credentialOf(t, f.claude))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if reply, err := cl.Tool(ctx, wire.Tool{Name: "conversations_search"}); err != nil || reply.Text != "ran" {
		t.Fatalf("the call before the switch = %+v, %v", reply, err)
	}
	switchTo(t, h, conv.SwitchTo{Harness: harness.Codex})
	if reply, err := cl.Tool(ctx, wire.Tool{Name: "conversations_search"}); codeOf(err) != wire.CodeCredential {
		t.Fatalf("a call of claude's connection after the switch = %+v, %v", reply, err)
	}
	if n := len(ft.recorded()); n != 1 {
		t.Fatalf("the tools ran %d times, want only the call before the switch", n)
	}
	// codex's own connection runs its calls.
	cx, err := toolHello(t, h, credentialOf(t, f.codex))
	if err != nil {
		t.Fatal(err)
	}
	if reply, err := cx.Tool(ctx, wire.Tool{Name: "conversations_search"}); err != nil || reply.Text != "ran" {
		t.Fatalf("a call of codex's connection = %+v, %v", reply, err)
	}
}

func TestAToolCallRunsInTheHostWithItsConversationAsCaller(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	ft := &fakeTools{run: func(ctx context.Context, name string) (tools.Result, error) {
		switch name {
		case "conversations_search":
			return tools.Result{Text: "One conversation.", Value: map[string]any{"scope": "worktree"}}, nil
		case "harnesses_list":
			return tools.Result{}, errors.New("codex could not be probed")
		}
		return tools.Result{}, fmt.Errorf("%w %q", tools.ErrUnknownTool, name)
	}}
	o.Tools = ft
	h := start(t, o)
	cl, err := toolHello(t, h, credentialOf(t, f.claude))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	reply, err := cl.Tool(ctx, wire.Tool{Name: "conversations_search", Arguments: json.RawMessage(`{"query":"parser"}`),
		Meta: json.RawMessage(`{"claudecode/toolUseId":"toolu_01"}`)})
	if err != nil || reply.Text != "One conversation." || string(reply.Result) != `{"scope":"worktree"}` || reply.IsError {
		t.Fatalf("the call = %+v, %v", reply, err)
	}
	calls := ft.recorded()
	want := fakeToolCall{caller: tools.Caller{Conversation: h.ID(), Cwd: o.Cwd}, name: "conversations_search", args: `{"query":"parser"}`}
	if len(calls) != 1 || calls[0] != want {
		t.Fatalf("the tools ran %+v, want %+v", calls, want)
	}

	// A tool that fails is a result the model reads; a name that is no
	// tool is the caller's error.
	if reply, err := cl.Tool(ctx, wire.Tool{Name: "harnesses_list"}); err != nil || !reply.IsError || reply.Text != "codex could not be probed" {
		t.Fatalf("a failing tool = %+v, %v", reply, err)
	}
	if _, err := cl.Tool(ctx, wire.Tool{Name: "rm"}); codeOf(err) != proto.CodeInvalid {
		t.Fatalf("no such tool = %v", err)
	}
	// A view cannot call tools.
	if err := dial(t, h).Call(ctx, wire.Tool{Name: "conversations_search"}, nil); codeOf(err) != proto.CodeUnsupported {
		t.Fatalf("ai.tool from a view = %v", err)
	}
}

func TestAToolResultLargerThanTheWireIsAnErrorAndTheConnectionGoesOn(t *testing.T) {
	// The tools keep their results within tools.MaxResult; a runner that
	// does not gets an error the MCP process can pass on, rather than a
	// connection closed under it.
	f := newFakes()
	o := options(t, f)
	o.Tools = &fakeTools{run: func(ctx context.Context, name string) (tools.Result, error) {
		if name == "big" {
			return tools.Result{Text: strings.Repeat("x", proto.MaxMessage)}, nil
		}
		return tools.Result{Text: "small"}, nil
	}}
	h := start(t, o)
	cl, err := toolHello(t, h, credentialOf(t, f.claude))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	var we *wire.Error
	if _, err := cl.Tool(ctx, wire.Tool{Name: "big"}); !errors.As(err, &we) || we.Code != proto.CodeInternal || !strings.Contains(we.Text, "larger than the wire takes") {
		t.Fatalf("a result larger than the wire = %v", err)
	}
	if reply, err := cl.Tool(ctx, wire.Tool{Name: "next"}); err != nil || reply.Text != "small" {
		t.Fatalf("the call after it on the same connection = %+v, %v", reply, err)
	}
}

func TestClosingTheConnectionCancelsARunningToolCall(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	running, cancelled := make(chan struct{}), make(chan struct{})
	o.Tools = &fakeTools{run: func(ctx context.Context, name string) (tools.Result, error) {
		close(running)
		<-ctx.Done()
		close(cancelled)
		return tools.Result{}, ctx.Err()
	}}
	h := start(t, o)
	cl, err := toolHello(t, h, credentialOf(t, f.claude))
	if err != nil {
		t.Fatal(err)
	}
	go cl.Tool(context.Background(), wire.Tool{Name: "conversations_search"})
	select {
	case <-running:
	case <-time.After(5 * time.Second):
		t.Fatal("the tool did not start")
	}
	// The read loop is not held by the call: the connection still reads,
	// so it sees the close.
	cl.Close()
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("closing the connection did not cancel the tool")
	}
}

// aSwitchRuns reports whether a switch of h is in progress.
func aSwitchRuns(t *testing.T, h *Host) bool {
	t.Helper()
	busy := false
	if err := h.do(context.Background(), func() { busy = h.sw != nil }); err != nil {
		t.Fatal(err)
	}
	return busy
}

func TestAnAnswerOnTheConnectionOfAWaitingSwitchReachesTheTurnItWaitsFor(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	ctx := context.Background()
	cl := dial(t, h)
	if err := cl.Watch(ctx); err != nil {
		t.Fatal(err)
	}
	claude := f.claude.Started()[0]
	ref, err := cl.Send(ctx, harness.Input{Text: "ask me"})
	if err != nil {
		t.Fatal(err)
	}
	claude.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnStarted}})
	claude.Push(harness.Event{Request: &harness.Request{ID: "q1", Kind: harness.RequestQuestion,
		Questions: []harness.Question{{ID: "x", Text: "Which?", Options: []harness.Option{{Label: "a"}}}}}})
	remoteUntil(t, cl, "the question", func(ev conv.Event) bool { return ev.Kind == conv.KindStatus && ev.Status == conv.Blocked })

	// The switch waits for the turn, which waits for the answer, which
	// comes on the same connection.
	done := make(chan error, 1)
	go func() { done <- cl.Switch(ctx, conv.SwitchTo{Harness: harness.Codex}) }()
	waitFor(t, "the switch to wait", func() bool { return aSwitchRuns(t, h) })
	actx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := cl.Answer(actx, "q1", harness.Answer{Answers: map[string][]string{"x": {"a"}}}); err != nil {
		t.Fatalf("the answer during the switch = %v", err)
	}
	if !slices.ContainsFunc(claude.Calls(), func(c harness.Call) bool { return c.Method == harness.CallAnswer && c.RequestID == "q1" }) {
		t.Fatalf("the answer did not reach claude: %+v", claude.Calls())
	}
	claude.Push(harness.Event{Resolved: &harness.Resolved{ID: "q1"}})
	claude.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnEnded, Status: harness.TurnOK}})
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ai.switch = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the switch did not end after the turn")
	}
	if s := h.Conversation().Snapshot(); s.Harness != harness.Codex {
		t.Fatalf("the conversation runs on %s", s.Harness)
	}
}

func TestClosingTheConnectionOrItsDeadlineGivesUpAWaitingSwitch(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	ctx := context.Background()
	claude := f.claude.Started()[0]
	ref, err := h.Conversation().Send(ctx, harness.Input{Text: "long"})
	if err != nil {
		t.Fatal(err)
	}
	claude.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnStarted}})

	// The client closes while the switch waits for the turn: the host
	// gives the switch up and stays on claude.
	cl := dial(t, h)
	go cl.Switch(ctx, conv.SwitchTo{Harness: harness.Codex})
	waitFor(t, "the switch to wait", func() bool { return aSwitchRuns(t, h) })
	cl.Close()
	waitFor(t, "the switch to be given up", func() bool { return !aSwitchRuns(t, h) })

	// The deadline of the client's context bounds the host's wait too:
	// the host gives the switch up even though the connection stays.
	cl = dial(t, h)
	dctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	// The host's wait ends first, or the client's: either way it fails.
	if err := cl.Switch(dctx, conv.SwitchTo{Harness: harness.Codex}); !errors.Is(err, context.DeadlineExceeded) &&
		!strings.Contains(fmt.Sprint(err), context.DeadlineExceeded.Error()) {
		t.Fatalf("a switch past its deadline = %v", err)
	}
	waitFor(t, "the switch past its deadline to be given up", func() bool { return !aSwitchRuns(t, h) })
	if len(f.codex.Options()) != 0 || h.Conversation().Snapshot().Harness != harness.Claude {
		t.Fatal("a switch given up moved the conversation")
	}
	// The connection goes on.
	if _, err := cl.State(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestAWatcherGetsTheLastEventsBeforeTheEndpointCloses(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	cl := dial(t, h)
	ctx := context.Background()
	if err := cl.Watch(ctx); err != nil {
		t.Fatal(err)
	}
	stop(t, h)
	var statuses []conv.Status
	for ev := range cl.Events() {
		if ev.Kind == conv.KindStatus {
			statuses = append(statuses, ev.Status)
		}
	}
	if len(statuses) == 0 || statuses[len(statuses)-1] != conv.Ended {
		t.Fatalf("the watcher saw the statuses %v before its connection ended", statuses)
	}
}

// rawWatcher connects to h, says hello as a view and subscribes, and then
// reads nothing more: what the host writes fills the socket's buffers.
func rawWatcher(t *testing.T, h *Host) net.Conn {
	t.Helper()
	c, err := net.Dial("unix", h.Socket())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	for i, req := range []proto.Typed{wire.Hello{Version: wire.Version, Role: wire.RoleView}, wire.Watch{}} {
		if err := proto.WriteMsg(c, proto.Request(uint64(i+1), req)); err != nil {
			t.Fatal(err)
		}
		if m, err := proto.ReadMsg(c); err != nil || m.T != proto.TypeOK {
			t.Fatalf("%s = %+v, %v", req.Type(), m, err)
		}
	}
	return c
}

func TestTheEndpointClosesWithinItsDrainWhenTwoWatchersStopReading(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	local := h.Conversation().Subscribe()
	defer local.Close()
	rawWatcher(t, h)
	rawWatcher(t, h)

	// Items of a megabyte each, far more than the buffers of a unix socket
	// hold: both event pumps block in a write.
	claude := f.claude.Started()[0]
	big := strings.Repeat("x", 1<<20)
	for i := range 8 {
		claude.Push(harness.Event{Item: &harness.Item{ID: fmt.Sprint("a", i), Type: harness.ItemAgent, State: harness.ItemDone, Text: big}})
	}
	for range 8 {
		next(t, local, "an item", func(ev conv.Event) bool { return ev.Harness != nil && ev.Harness.Item != nil })
	}
	time.Sleep(100 * time.Millisecond) // the pumps reach their blocked writes

	h.Stop()
	select {
	case <-h.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the host did not stop within 5s while two watchers did not read")
	}
}

func TestASendWaitingForASwitchLetsTheAnswerTheSwitchNeedsThrough(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	ctx := context.Background()
	cl := dial(t, h)
	if err := cl.Watch(ctx); err != nil {
		t.Fatal(err)
	}
	claude := f.claude.Started()[0]
	ref, err := cl.Send(ctx, harness.Input{Text: "ask me"})
	if err != nil {
		t.Fatal(err)
	}
	claude.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnStarted}})
	claude.Push(harness.Event{Request: &harness.Request{ID: "q1", Kind: harness.RequestQuestion,
		Questions: []harness.Question{{ID: "x", Text: "Which?", Options: []harness.Option{{Label: "a"}}}}}})
	remoteUntil(t, cl, "the question", func(ev conv.Event) bool { return ev.Kind == conv.KindStatus && ev.Status == conv.Blocked })

	// The switch waits for the turn, the turn for the answer; a message
	// sent on the same connection before the answer waits for the switch.
	switched := make(chan error, 1)
	go func() { switched <- cl.Switch(ctx, conv.SwitchTo{Harness: harness.Codex}) }()
	waitFor(t, "the switch to wait", func() bool { return aSwitchRuns(t, h) })
	sent := make(chan error, 1)
	go func() {
		_, err := cl.Send(ctx, harness.Input{Text: "after the switch"})
		sent <- err
	}()
	time.Sleep(100 * time.Millisecond) // the message reaches the host first
	actx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := cl.Answer(actx, "q1", harness.Answer{Answers: map[string][]string{"x": {"a"}}}); err != nil {
		t.Fatalf("the answer behind a message that waits for the switch = %v", err)
	}
	claude.Push(harness.Event{Resolved: &harness.Resolved{ID: "q1"}})
	claude.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnEnded, Status: harness.TurnOK}})
	for what, ch := range map[string]chan error{"the switch": switched, "the message": sent} {
		select {
		case err := <-ch:
			if err != nil {
				t.Fatalf("%s = %v", what, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s did not end after the turn", what)
		}
	}
	codex := f.codex.Started()[0]
	if c := codex.Calls(); !slices.ContainsFunc(c, func(c harness.Call) bool { return c.Method == harness.CallSend && c.Input.Text == "after the switch" }) {
		t.Fatalf("the message did not reach codex: %+v", c)
	}
}

func TestTheMessagesOfOneConnectionReachTheHarnessInTheOrderSent(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	c, err := net.Dial("unix", h.Socket())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := proto.WriteMsg(c, proto.Request(1, wire.Hello{Version: wire.Version, Role: wire.RoleView})); err != nil {
		t.Fatal(err)
	}
	if _, err := proto.ReadMsg(c); err != nil {
		t.Fatal(err)
	}
	// Written at once, without waiting for a reply between them.
	const n = 20
	for i := range n {
		if err := proto.WriteMsg(c, proto.Request(uint64(i+2), wire.Send{Text: fmt.Sprint(i), Delivery: harness.Queue})); err != nil {
			t.Fatal(err)
		}
	}
	for range n {
		if m, err := proto.ReadMsg(c); err != nil || m.T != proto.TypeOK {
			t.Fatalf("a reply = %s, %v", m.Body, err)
		}
	}
	var texts []string
	for _, call := range f.claude.Started()[0].Calls() {
		if call.Method == harness.CallSend {
			texts = append(texts, call.Input.Text)
		}
	}
	for i, text := range texts {
		if text != fmt.Sprint(i) {
			t.Fatalf("claude got the messages %v", texts)
		}
	}
	if len(texts) != n {
		t.Fatalf("claude got the messages %v", texts)
	}
}

func TestAiCancelGivesUpAWaitingSwitchAndTheConnectionGoesOn(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	ctx := context.Background()
	claude := f.claude.Started()[0]
	ref, err := h.Conversation().Send(ctx, harness.Input{Text: "long"})
	if err != nil {
		t.Fatal(err)
	}
	claude.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnStarted}})

	// A context without a deadline, cancelled while the switch waits.
	cl := dial(t, h)
	sctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- cl.Switch(sctx, conv.SwitchTo{Harness: harness.Codex}) }()
	waitFor(t, "the switch to wait", func() bool { return aSwitchRuns(t, h) })
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled switch = %v", err)
	}
	waitFor(t, "the cancelled switch to be given up", func() bool { return !aSwitchRuns(t, h) })

	// The turn ends later: the conversation stays on claude.
	claude.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnEnded, Status: harness.TurnOK}})
	time.Sleep(100 * time.Millisecond)
	if len(f.codex.Options()) != 0 || h.Conversation().Snapshot().Harness != harness.Claude {
		t.Fatal("a cancelled switch moved the conversation after the turn")
	}
	if _, err := cl.State(ctx); err != nil {
		t.Fatalf("the connection after the cancel: %v", err)
	}
}

func TestARemoteViewSetsTheModelCompactsAndCompletesThroughTheEndpoint(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	claude := f.claude.Started()[0]
	claude.SetComplete(func(prefix string) []string { return []string{prefix + "a.go", prefix + "b\x1b.go"} })
	r := dialRemote(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := r.SetModel(ctx, "claude-opus-5-5", "high"); err != nil {
		t.Fatal(err)
	}
	if err := r.Compact(ctx); err != nil {
		t.Fatal(err)
	}
	if err := r.Command(ctx, "review", "main"); err != nil {
		t.Fatal(err)
	}
	paths, err := r.Complete(ctx, "internal/")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(paths, []string{"internal/a.go", "internal/b.go"}) {
		t.Fatalf("Complete = %q", paths)
	}
	var got []harness.Call
	for _, c := range claude.Calls() {
		if c.Method != harness.CallSend {
			got = append(got, c)
		}
	}
	want := []harness.Call{
		{Method: harness.CallSetModel, Model: "claude-opus-5-5", Effort: "high"},
		{Method: harness.CallCompact},
		{Method: harness.CallCommand, Name: "review", Args: "main"},
		{Method: harness.CallComplete, Prefix: "internal/"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("claude got %+v, want %+v", got, want)
	}
}

func TestAnUnsupportedCallStaysUnsupportedAcrossTheWire(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	claude := f.claude.Started()[0]
	r := dialRemote(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	claude.FailNext(harness.CallComplete, fmt.Errorf("claude: completing files: %w", errors.ErrUnsupported))
	_, err := r.Complete(ctx, "x")
	if !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("an unsupported Complete over the wire = %v, want errors.ErrUnsupported", err)
	}
	var we *wire.Error
	if !errors.As(err, &we) || we.Code != wire.CodeNotOffered || !strings.Contains(we.Text, "completing files") {
		t.Fatalf("an unsupported Complete is not the host's err of code %s: %v", wire.CodeNotOffered, err)
	}
	// A failure stays a failure.
	claude.FailNext(harness.CallCommand, errors.New("claude: the command failed"))
	if err := r.Command(ctx, "review", ""); err == nil || errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("a failed Command over the wire = %v", err)
	}
	// The connection goes on.
	if err := r.Compact(ctx); err != nil {
		t.Fatalf("a Compact after the refusals = %v", err)
	}
}

// rawView connects to h and says hello as a view, for a test that writes
// the requests itself; the connection closes when the test ends.
func rawView(t *testing.T, h *Host) net.Conn {
	t.Helper()
	c, err := net.Dial("unix", h.Socket())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if err := proto.WriteMsg(c, proto.Request(1, wire.Hello{Version: wire.Version, Role: wire.RoleView})); err != nil {
		t.Fatal(err)
	}
	if m, err := proto.ReadMsg(c); err != nil || m.T != proto.TypeOK {
		t.Fatalf("ai.hello = %+v, %v", m, err)
	}
	return c
}

// rawReplies reads n replies from c, within ten seconds, by their ids.
func rawReplies(t *testing.T, c net.Conn, n int) map[uint64]proto.Msg {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(10 * time.Second))
	defer c.SetReadDeadline(time.Time{})
	out := map[uint64]proto.Msg{}
	for len(out) < n {
		m, err := proto.ReadMsg(c)
		if err != nil {
			t.Fatalf("after the replies %v: %v", slices.Sorted(maps.Keys(out)), err)
		}
		out[m.ID] = m
	}
	return out
}

func TestAiCancelGivesUpACompleteThatWaitsForASwitch(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	ctx := context.Background()
	claude := f.claude.Started()[0]
	ref, err := h.Conversation().Send(ctx, harness.Input{Text: "long"})
	if err != nil {
		t.Fatal(err)
	}
	claude.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnStarted}})
	switched := make(chan error, 1)
	go func() { switched <- h.Conversation().Switch(ctx, conv.SwitchTo{Harness: harness.Codex}) }()
	waitFor(t, "the switch to wait", func() bool { return aSwitchRuns(t, h) })

	// That the client sends ai.cancel when the context of its call ends
	// is wire's test; here the host gets it, and both replies come while
	// the switch still waits.
	c := rawView(t, h)
	for _, req := range []proto.Msg{proto.Request(2, wire.Complete{Prefix: "internal/"}), proto.Request(3, wire.Cancel{Request: 2})} {
		if err := proto.WriteMsg(c, req); err != nil {
			t.Fatal(err)
		}
	}
	replies := rawReplies(t, c, 2)
	if m := replies[3]; m.T != proto.TypeOK {
		t.Fatalf("ai.cancel = %s %s", m.T, m.Body)
	}
	if m := replies[2]; m.T != proto.TypeErr {
		t.Fatalf("the cancelled ai.complete = %s %s", m.T, m.Body)
	}
	if !aSwitchRuns(t, h) {
		t.Fatal("the switch ended before the turn")
	}
	// The host gave it up: a call behind it on the same connection runs
	// once the switch is over, and the given-up one never reaches a harness.
	if err := proto.WriteMsg(c, proto.Request(4, wire.Model{Model: "gpt-6-luna"})); err != nil {
		t.Fatal(err)
	}
	claude.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnEnded, Status: harness.TurnOK}})
	select {
	case err := <-switched:
		if err != nil {
			t.Fatalf("the switch = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the switch did not end after the turn")
	}
	if m := rawReplies(t, c, 1)[4]; m.T != proto.TypeOK {
		t.Fatalf("ai.model behind the given-up call = %s %s", m.T, m.Body)
	}
	codex := f.codex.Started()[0]
	for _, fk := range []*harness.Fake{claude, codex} {
		for _, c := range fk.Calls() {
			if c.Method == harness.CallComplete {
				t.Fatalf("a given-up Complete reached a harness: %+v", c)
			}
		}
	}
	if !slices.ContainsFunc(codex.Calls(), func(c harness.Call) bool { return c.Method == harness.CallSetModel }) {
		t.Fatalf("the SetModel behind the given-up Complete did not reach codex: %+v", codex.Calls())
	}
}

func TestAControlCallCancelledWhileItWaitsBehindAnotherIsNeverMade(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	claude := f.claude.Started()[0]
	// As codex's SetModel, the harness's calls do not look at the context.
	claude.SetIgnoreContext(true)
	entered, release := make(chan struct{}, 1), make(chan struct{})
	claude.SetComplete(func(string) []string {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		return nil
	})
	c := rawView(t, h)
	if err := proto.WriteMsg(c, proto.Request(2, wire.Complete{Prefix: "p"})); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the first call did not reach the harness")
	}
	// Behind it wait the control calls, each cancelled before the sender
	// reaches it; many, since the owner may take one whose context ended.
	var queued []proto.Typed
	for range 4 {
		queued = append(queued, wire.Model{Model: "m", Effort: "high"}, wire.Compact{}, wire.Command{Name: "review"}, wire.Complete{Prefix: "q"})
	}
	id := uint64(3)
	var ids []uint64
	for _, r := range queued {
		if err := proto.WriteMsg(c, proto.Request(id, r)); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
		id++
	}
	for _, q := range ids {
		if err := proto.WriteMsg(c, proto.Request(id, wire.Cancel{Request: q})); err != nil {
			t.Fatal(err)
		}
		id++
	}
	cancels := rawReplies(t, c, len(ids))
	for i := range ids {
		if m := cancels[ids[len(ids)-1]+1+uint64(i)]; m.T != proto.TypeOK {
			t.Fatalf("ai.cancel %d = %s %s", i, m.T, m.Body)
		}
	}
	close(release)
	replies := rawReplies(t, c, len(ids)+1)
	if m := replies[2]; m.T != proto.TypeOK {
		t.Fatalf("the first call = %s %s", m.T, m.Body)
	}
	for i, q := range ids {
		if m := replies[q]; m.T != proto.TypeErr {
			t.Fatalf("the cancelled %s = %s %s", queued[i].Type(), m.T, m.Body)
		}
	}
	var made []harness.Call
	for _, call := range claude.Calls() {
		if call.Method != harness.CallSend {
			made = append(made, call)
		}
	}
	if len(made) != 1 || made[0].Method != harness.CallComplete || made[0].Prefix != "p" {
		t.Fatalf("claude got the calls %+v, want only the first Complete", made)
	}
}

func TestAnUnsupportedCommandWithALongNameIsRefusedAndTheConnectionGoesOn(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	claude := f.claude.Started()[0]
	r := dialRemote(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// The request fits the wire; the error, which echoes the name as
	// codex's does, would not.
	long := strings.Repeat("x", proto.MaxMessage-64)
	unsupported := fmt.Errorf("codex: running /%s: %w", long, errors.ErrUnsupported)
	if req, reply := proto.Request(2, wire.Command{Name: long}), proto.ErrReply(2, wire.CodeNotOffered, unsupported.Error()); len(req.Body) > proto.MaxMessage || len(reply.Body) <= proto.MaxMessage {
		t.Fatalf("the request has %d bytes and the whole error's reply %d, around the bound of %d", len(req.Body), len(reply.Body), proto.MaxMessage)
	}
	claude.FailNext(harness.CallCommand, unsupported)
	err := r.Command(ctx, long, "")
	var we *wire.Error
	if !errors.Is(err, errors.ErrUnsupported) || !errors.As(err, &we) || we.Code != wire.CodeNotOffered {
		t.Fatalf("an unsupported Command with a long name = %v, want the code %s", err, wire.CodeNotOffered)
	}
	if len(we.Text) > errTextMax || !strings.HasPrefix(we.Text, "codex: running /xxx") {
		t.Fatalf("the error's text has %d bytes and begins %q", len(we.Text), conv.CutText(we.Text, 40))
	}
	if err := r.Compact(ctx); err != nil {
		t.Fatalf("a Compact after the refusal = %v", err)
	}
}

func TestTheControlCallsOfAConnectionRunInLineWithItsMessages(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	c, err := net.Dial("unix", h.Socket())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := proto.WriteMsg(c, proto.Request(1, wire.Hello{Version: wire.Version, Role: wire.RoleView})); err != nil {
		t.Fatal(err)
	}
	if _, err := proto.ReadMsg(c); err != nil {
		t.Fatal(err)
	}
	// Written at once, without waiting for a reply between them.
	reqs := []proto.Typed{
		wire.Send{Text: "0", Delivery: harness.Queue},
		wire.Model{Model: "m1"},
		wire.Send{Text: "1", Delivery: harness.Queue},
		wire.Command{Name: "review"},
		wire.Compact{},
		wire.Send{Text: "2", Delivery: harness.Queue},
		wire.Complete{Prefix: "p"},
		wire.Model{Effort: "low"},
	}
	for i, r := range reqs {
		if err := proto.WriteMsg(c, proto.Request(uint64(i+2), r)); err != nil {
			t.Fatal(err)
		}
	}
	for range reqs {
		if m, err := proto.ReadMsg(c); err != nil || m.T != proto.TypeOK {
			t.Fatalf("a reply = %s, %v", m.Body, err)
		}
	}
	var got []string
	for _, call := range f.claude.Started()[0].Calls() {
		got = append(got, call.Method+":"+call.Input.Text+call.Model+call.Effort+call.Name+call.Prefix)
	}
	want := []string{"Send:0", "SetModel:m1", "Send:1", "Command:review", "Compact:", "Send:2", "Complete:p", "SetModel:low"}
	if !slices.Equal(got, want) {
		t.Fatalf("claude got the calls %v, want %v", got, want)
	}
}

// endpointConns returns the number of connections h's endpoint serves.
func endpointConns(h *Host) int {
	h.ep.mu.Lock()
	defer h.ep.mu.Unlock()
	return len(h.ep.conns)
}

// interrupted reports whether the fake got an Interrupt.
func interrupted(f *harness.Fake) bool {
	return slices.ContainsFunc(f.Calls(), func(c harness.Call) bool { return c.Method == harness.CallInterrupt })
}

func TestClosingTheConnectionReleasesAnInterruptTheHarnessDoesNotAnswer(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	claude := f.claude.Started()[0]
	claude.SetInterruptUnanswered(true)
	c := rawView(t, h)
	if err := proto.WriteMsg(c, proto.Request(2, wire.Interrupt{})); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the interrupt to reach claude", func() bool { return interrupted(claude) })
	if n := endpointConns(h); n != 1 {
		t.Fatalf("the endpoint serves %d connections, want 1", n)
	}
	// The caller gives up, as the MCP call past its deadline does: the
	// host sees the close while the interrupt still waits, gives the
	// interrupt up and lets the connection go, well before interruptWait.
	c.Close()
	waitFor(t, "the connection to be let go", func() bool { return endpointConns(h) == 0 })
}

func TestAnInterruptTheHarnessDoesNotAnswerFailsWithinItsBoundAndTheConnectionGoesOn(t *testing.T) {
	was := interruptWait
	interruptWait = 200 * time.Millisecond
	t.Cleanup(func() { interruptWait = was })
	f := newFakes()
	h := start(t, options(t, f))
	claude := f.claude.Started()[0]
	claude.SetInterruptUnanswered(true)
	c := rawView(t, h)
	// The request behind the interrupt is read before the interrupt is
	// answered, so the close after it is not seen until then: the bound
	// answers the interrupt, and the requests after it are answered too.
	for i, r := range []proto.Typed{wire.Interrupt{}, wire.State{}} {
		if err := proto.WriteMsg(c, proto.Request(uint64(i+2), r)); err != nil {
			t.Fatal(err)
		}
	}
	replies := rawReplies(t, c, 2)
	if m := replies[2]; m.T != proto.TypeErr || !strings.Contains(string(m.Body), context.DeadlineExceeded.Error()) {
		t.Fatalf("the unanswered ai.interrupt = %s %s", m.T, m.Body)
	}
	if m := replies[3]; m.T != proto.TypeOK {
		t.Fatalf("ai.state after it = %s %s", m.T, m.Body)
	}
}
