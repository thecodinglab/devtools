package host

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/store"
)

// snapFake is a stand-in for devgit.SnapshotTop: it notes each call, with
// how many messages the harness had been sent by then, and answers with
// the tree of the call's number, or as fn says when fn is set, and with
// the top level "/top-of-" and the tree.
type snapFake struct {
	fake func() *harness.Fake // the harness the host runs, once it runs

	mu    sync.Mutex
	dirs  []string
	sends []int // the Sends the harness had recorded at each call
	fn    func(ctx context.Context, n int) (string, error)
}

func (s *snapFake) snapshot(ctx context.Context, dir string) (tree, top string, err error) {
	s.mu.Lock()
	s.dirs = append(s.dirs, dir)
	s.sends = append(s.sends, len(calledWith(s.fake(), harness.CallSend)))
	n, fn := len(s.dirs), s.fn
	s.mu.Unlock()
	if fn != nil {
		tree, err = fn(ctx, n)
	} else {
		tree = fmt.Sprintf("tree-%d", n)
	}
	if tree == "" {
		return "", "", err
	}
	return tree, "/top-of-" + tree, err
}

func (s *snapFake) calls() ([]string, []int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.dirs...), append([]int(nil), s.sends...)
}

// logLines collects the lines a host logs, passing them on to the test.
type logLines struct {
	t     *testing.T
	mu    sync.Mutex
	lines []string
}

func (l *logLines) add(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	l.mu.Lock()
	l.lines = append(l.lines, line)
	l.mu.Unlock()
	l.t.Log(line)
}

func (l *logLines) find(sub string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, line := range l.lines {
		if strings.Contains(line, sub) {
			return true
		}
	}
	return false
}

// snapHost starts a host on the fake claude whose directory holds a .git,
// so that it looks like a worktree, and which takes its snapshots with a
// snapFake. It returns the host, the fake harness, the snapFake and the
// host's log.
func snapHost(t *testing.T) (*Host, *harness.Fake, *snapFake, *logLines) {
	t.Helper()
	return snapHostOn(t, harness.Claude)
}

// snapHostOn is snapHost on the fake of the harness name.
func snapHostOn(t *testing.T, name harness.Name) (*Host, *harness.Fake, *snapFake, *logLines) {
	t.Helper()
	f := newFakes()
	o := options(t, f)
	o.Harness = name
	if err := os.Mkdir(filepath.Join(o.Cwd, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	driver := f.claude
	if name == harness.Codex {
		driver = f.codex
	}
	snap := &snapFake{fake: func() *harness.Fake { return driver.Started()[0] }}
	logs := &logLines{t: t}
	o.Snapshot, o.Log = snap.snapshot, logs.add
	h := start(t, o)
	return h, driver.Started()[0], snap, logs
}

// sendResult is what a Send returned, for a Send run on a goroutine.
type sendResult struct {
	ref harness.TurnRef
	err error
}

// sendAsync runs a Send of text with delivery d through c on a goroutine
// of its own and returns the channel its result comes on.
func sendAsync(c conv.Conversation, text string, d harness.Delivery) <-chan sendResult {
	out := make(chan sendResult, 1)
	go func() {
		ref, err := c.Send(context.Background(), harness.Input{Text: text, Delivery: d})
		out <- sendResult{ref, err}
	}()
	return out
}

// result returns what comes on ch, failing the test when nothing does
// within five seconds.
func result[T any](t *testing.T, what string, ch <-chan T) T {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not return within 5s", what)
		panic("unreachable")
	}
}

// blockSnapshots makes every snapshot of snap block until the returned
// release is called, telling each start on the returned channel. A
// snapshot whose context ends first returns its error. release may be
// called more than once; the test's end calls it too.
func blockSnapshots(t *testing.T, snap *snapFake) (taking <-chan int, release func()) {
	t.Helper()
	gate := make(chan struct{})
	var once sync.Once
	release = func() { once.Do(func() { close(gate) }) }
	t.Cleanup(release)
	started := make(chan int, 8)
	snap.mu.Lock()
	snap.fn = func(ctx context.Context, n int) (string, error) {
		started <- n
		select {
		case <-gate:
			return fmt.Sprintf("tree-%d", n), nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	snap.mu.Unlock()
	return started, release
}

// turnBase reads the record of h from its file and returns its base.
func turnBase(t *testing.T, h *Host) *store.TurnBase {
	t.Helper()
	r, err := h.dir.ReadRecord(h.ID())
	if err != nil {
		t.Fatal(err)
	}
	return r.TurnBase
}

// runTurn pushes the start and the end of the turn of ref to fake, as the
// harness would run it, and waits until the conversation is idle again.
func runTurn(t *testing.T, h *Host, fake *harness.Fake, id string, ref harness.TurnRef) {
	t.Helper()
	fake.Push(harness.Event{Turn: &harness.Turn{ID: id, Ref: ref, Phase: harness.TurnStarted}})
	fake.Push(harness.Event{Turn: &harness.Turn{ID: id, Ref: ref, Phase: harness.TurnEnded, Status: harness.TurnOK}})
	waitFor(t, "the end of "+id, func() bool { return h.Conversation().Snapshot().Status == conv.Idle })
}

func TestATurnFromIdleRecordsTheSnapshotTakenBeforeItsMessage(t *testing.T) {
	h, fake, snap, _ := snapHost(t)
	ctx := context.Background()
	before := time.Now()
	ref, err := h.Conversation().Send(ctx, harness.Input{Text: "first"})
	if err != nil {
		t.Fatal(err)
	}
	dirs, sends := snap.calls()
	if len(dirs) != 1 || dirs[0] != h.cwd || sends[0] != 0 {
		t.Fatalf("the snapshots were of %v with %v messages sent before each, want one of %s before any", dirs, sends, h.cwd)
	}
	if got := calledWith(fake, harness.CallSend); len(got) != 1 || got[0].Input.Text != "first" {
		t.Fatalf("the harness got %+v", got)
	}
	b := turnBase(t, h)
	if b == nil || b.Ref != ref || b.Tree != "tree-1" || b.Dir != h.cwd || b.Top != "/top-of-tree-1" || b.Started.Before(before.Add(-time.Second)) {
		t.Fatalf("the record's base is %+v, want tree-1 of %s for %s", b, h.cwd, ref)
	}

	// The next turn from idle takes a base of its own.
	runTurn(t, h, fake, "t1", ref)
	ref2, err := h.Conversation().Send(ctx, harness.Input{Text: "second"})
	if err != nil {
		t.Fatal(err)
	}
	if b := turnBase(t, h); b == nil || b.Ref != ref2 || b.Tree != "tree-2" {
		t.Fatalf("after the second turn's message the base is %+v, want tree-2 for %s", b, ref2)
	}
}

func TestAMessageFromIdleTakesASnapshotWhateverItsDelivery(t *testing.T) {
	// Queue and steer say where a message goes when a turn runs; with
	// none running, either starts a turn of its own from the worktree as
	// it is, so either takes a new base.
	h, fake, snap, _ := snapHost(t)
	c := h.Conversation()
	ctx := context.Background()
	for i, d := range []harness.Delivery{harness.Queue, harness.Steer, harness.Queue} {
		ref, err := c.Send(ctx, harness.Input{Text: "next", Delivery: d})
		if err != nil {
			t.Fatal(err)
		}
		if dirs, _ := snap.calls(); len(dirs) != i+1 {
			t.Fatalf("message %d (%v): %d snapshots were taken, want %d", i+1, d, len(dirs), i+1)
		}
		want := fmt.Sprintf("tree-%d", i+1)
		if b := turnBase(t, h); b == nil || b.Ref != ref || b.Tree != want {
			t.Fatalf("message %d (%v): the base is %+v, want %s for %s", i+1, d, b, want, ref)
		}
		runTurn(t, h, fake, fmt.Sprintf("t%d", i+1), ref)
	}
}

func TestASteeredOrQueuedMessageTakesNoNewSnapshot(t *testing.T) {
	h, fake, snap, _ := snapHost(t)
	c := h.Conversation()
	ctx := context.Background()
	ref, err := c.Send(ctx, harness.Input{Text: "first"})
	if err != nil {
		t.Fatal(err)
	}
	// Sent with nothing running, the message's turn is about to start:
	// a message sent before it does is not one from idle either.
	if _, err := c.Send(ctx, harness.Input{Text: "early", Delivery: harness.Steer}); err != nil {
		t.Fatal(err)
	}
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnStarted}})
	waitFor(t, "the turn's start", func() bool {
		var n int
		h.do(ctx, func() { n = len(h.running) })
		return n == 1
	})
	for _, d := range []harness.Delivery{harness.Steer, harness.Queue, harness.Now} {
		if _, err := c.Send(ctx, harness.Input{Text: "more", Delivery: d}); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Command(ctx, "review", ""); err != nil {
		t.Fatal(err)
	}
	if dirs, _ := snap.calls(); len(dirs) != 1 {
		t.Fatalf("%d snapshots were taken, want the first message's only", len(dirs))
	}
	if b := turnBase(t, h); b == nil || b.Ref != ref || b.Tree != "tree-1" {
		t.Fatalf("the base is %+v, want the first message's", b)
	}
	if n := len(calledWith(fake, harness.CallSend)); n != 5 {
		t.Fatalf("the harness got %d messages, want 5", n)
	}
}

func TestACommandFromIdleTakesNoSnapshot(t *testing.T) {
	h, fake, snap, _ := snapHost(t)
	if err := h.Conversation().Command(context.Background(), "review", "main"); err != nil {
		t.Fatal(err)
	}
	if err := h.Conversation().Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	if dirs, _ := snap.calls(); len(dirs) != 0 {
		t.Fatalf("a slash command took %d snapshots", len(dirs))
	}
	if len(calledWith(fake, harness.CallCommand)) != 1 || turnBase(t, h) != nil {
		t.Fatalf("the command did not go, or left a base %+v", turnBase(t, h))
	}
}

func TestATurnThatStartsDuringTheSnapshotMakesTheMessageASteer(t *testing.T) {
	h, fake, snap, _ := snapHost(t)
	snap.fn = func(ctx context.Context, n int) (string, error) {
		// Another view's turn starts while the files are read.
		fake.Push(harness.Event{Turn: &harness.Turn{ID: "other", Ref: "elsewhere", Phase: harness.TurnStarted}})
		// This runs on the snapshot's goroutine, where the test cannot
		// fail: a start not folded in within the bound fails the check of
		// the base below instead.
		for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			var running int
			h.do(ctx, func() { running = len(h.running) })
			if running == 1 {
				break
			}
		}
		return "tree-raced", nil
	}
	ref, err := h.Conversation().Send(context.Background(), harness.Input{Text: "late", Delivery: harness.Steer})
	if err != nil {
		t.Fatal(err)
	}
	if b := turnBase(t, h); b != nil {
		t.Fatalf("a message that met a running turn left the base %+v", b)
	}
	// Steered into that turn, the message shares its end: nothing is left
	// about to start, and the conversation goes idle with it.
	fake.Push(harness.Event{Turn: &harness.Turn{ID: "other", Ref: "elsewhere", Covers: []harness.TurnRef{ref}, Phase: harness.TurnEnded, Status: harness.TurnOK}})
	waitFor(t, "idle after the turn", func() bool { return h.Conversation().Snapshot().Status == conv.Idle })
}

func TestASlowSnapshotIsCutAtItsBoundAndTheMessageStillGoes(t *testing.T) {
	h, fake, snap, logs := snapHost(t)
	ctx := context.Background()
	ref, err := h.Conversation().Send(ctx, harness.Input{Text: "first"})
	if err != nil {
		t.Fatal(err)
	}
	runTurn(t, h, fake, "t1", ref)

	// A snapshot that blocks for 10 s whatever its context says.
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	snap.fn = func(ctx context.Context, n int) (string, error) {
		select {
		case <-time.After(10 * time.Second):
		case <-release:
		}
		return "tree-slow", nil
	}
	began := time.Now()
	if _, err := h.Conversation().Send(ctx, harness.Input{Text: "second"}); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(began); took < snapshotWait-100*time.Millisecond || took > snapshotWait+time.Second {
		t.Fatalf("the message went after %v, want about %v", took, snapshotWait)
	}
	if n := len(calledWith(fake, harness.CallSend)); n != 2 {
		t.Fatalf("the harness got %d messages, want 2", n)
	}
	if b := turnBase(t, h); b == nil || b.Ref != ref || b.Tree != "tree-1" {
		t.Fatalf("the base is %+v, want the first turn's", b)
	}
	if !logs.find("no snapshot within") {
		t.Fatal("the cut snapshot was not logged")
	}
}

func TestAFailedSnapshotLeavesTheBaseAndIsLogged(t *testing.T) {
	h, fake, snap, logs := snapHost(t)
	ctx := context.Background()
	ref, err := h.Conversation().Send(ctx, harness.Input{Text: "first"})
	if err != nil {
		t.Fatal(err)
	}
	runTurn(t, h, fake, "t1", ref)
	snap.fn = func(context.Context, int) (string, error) {
		return "", errors.New("devgit: git write-tree: the object store is full")
	}
	if _, err := h.Conversation().Send(ctx, harness.Input{Text: "second"}); err != nil {
		t.Fatal(err)
	}
	if n := len(calledWith(fake, harness.CallSend)); n != 2 {
		t.Fatalf("the harness got %d messages, want 2", n)
	}
	if b := turnBase(t, h); b == nil || b.Ref != ref || b.Tree != "tree-1" {
		t.Fatalf("the base is %+v, want the first turn's", b)
	}
	if !logs.find("the object store is full") {
		t.Fatal("the failed snapshot was not logged")
	}
}

func TestADirectoryInNoGitWorktreeTakesNoSnapshot(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	snap := &snapFake{fake: func() *harness.Fake { return f.claude.Started()[0] }}
	o.Snapshot = snap.snapshot
	h := start(t, o)
	if _, err := h.Conversation().Send(context.Background(), harness.Input{Text: "first"}); err != nil {
		t.Fatal(err)
	}
	if dirs, _ := snap.calls(); len(dirs) != 0 || turnBase(t, h) != nil {
		t.Fatalf("a directory without a .git above it was snapshotted: %v", dirs)
	}
}

func TestInWorktreeLooksForADotGitUpToItsBound(t *testing.T) {
	root := t.TempDir()
	deep := filepath.Join(root, "a", "b", "c")
	if err := os.MkdirAll(deep, 0o700); err != nil {
		t.Fatal(err)
	}
	if inWorktree(deep) || inWorktree("") || inWorktree("a/b") {
		t.Fatal("a directory with no .git above it is in a worktree")
	}
	// A linked worktree's .git is a file.
	if err := os.WriteFile(filepath.Join(root, "a", ".git"), []byte("gitdir: /elsewhere\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !inWorktree(deep) || !inWorktree(filepath.Join(root, "a")) || inWorktree(root) {
		t.Fatal("the .git file of a linked worktree is not found from below it")
	}
	// Deeper than the bound below it, the answer is git's.
	far := root
	for range maxGitWalk + 1 {
		far = filepath.Join(far, "d")
	}
	if err := os.MkdirAll(far, 0o700); err != nil {
		t.Fatal(err)
	}
	if !inWorktree(far) {
		t.Fatal("past the bound the walk does not leave the answer to git")
	}
}

func TestAMessageSentDuringTheSnapshotOfAnotherWaitsUntilThatOneHasGone(t *testing.T) {
	h, fake, snap, _ := snapHost(t)
	taking, release := blockSnapshots(t, snap)
	first := sendAsync(h.Conversation(), "first", harness.Queue)
	result(t, "the first snapshot", taking)

	// Two other views send a message and a command while the snapshot of
	// the first message is taken: the conversation is idle as far as the
	// harness knows, but neither may start a turn ahead of that message.
	second := sendAsync(h.Conversation(), "second", harness.Queue)
	command := make(chan error, 1)
	go func() { command <- h.Conversation().Command(context.Background(), "review", "") }()
	time.Sleep(200 * time.Millisecond)
	if calls := fake.Calls(); len(calls) != 0 {
		t.Fatalf("during the first message's snapshot the harness got %+v", calls)
	}
	release()
	a, b := result(t, "the first Send", first), result(t, "the second Send", second)
	if a.err != nil || b.err != nil {
		t.Fatalf("the Sends returned %v and %v", a.err, b.err)
	}
	if err := result(t, "the command", command); err != nil {
		t.Fatal(err)
	}
	calls := fake.Calls()
	if len(calls) != 3 || calls[0].Method != harness.CallSend || calls[0].Input.Text != "first" {
		t.Fatalf("the harness got %+v, want the first message first", calls)
	}
	if dirs, _ := snap.calls(); len(dirs) != 1 {
		t.Fatalf("%d snapshots were taken, want the first message's only", len(dirs))
	}
	if base := turnBase(t, h); base == nil || base.Ref != a.ref || base.Tree != "tree-1" {
		t.Fatalf("the base is %+v, want tree-1 for %s", base, a.ref)
	}
}

func TestAnInterruptDuringTheSnapshotStopsTheMessageBeforeTheHarness(t *testing.T) {
	h, fake, snap, _ := snapHost(t)
	taking, release := blockSnapshots(t, snap)
	first := sendAsync(h.Conversation(), "first", harness.Queue)
	result(t, "the snapshot", taking)
	if st := h.Conversation().Snapshot().Status; st != conv.Working {
		t.Fatalf("while the snapshot is taken the status is %s", st)
	}
	// Another view interrupts what it sees working: it returns at once,
	// not after the snapshot.
	interrupted := make(chan error, 1)
	go func() { interrupted <- h.Conversation().Interrupt(context.Background(), false) }()
	if err := result(t, "the interrupt", interrupted); err != nil {
		t.Fatal(err)
	}
	release()
	if r := result(t, "the Send", first); !errors.Is(r.err, errCut) {
		t.Fatalf("the interrupted Send returned %q, %v", r.ref, r.err)
	}
	if got := calledWith(fake, harness.CallSend); len(got) != 0 {
		t.Fatalf("the interrupted message reached the harness: %+v", got)
	}
	waitFor(t, "idle", func() bool { return h.Conversation().Snapshot().Status == conv.Idle })
	if base := turnBase(t, h); base != nil {
		t.Fatalf("the interrupted message left the base %+v", base)
	}

	// The next message from idle goes, with a snapshot of its own.
	ref, err := h.Conversation().Send(context.Background(), harness.Input{Text: "again"})
	if err != nil {
		t.Fatal(err)
	}
	if base := turnBase(t, h); base == nil || base.Ref != ref || base.Tree != "tree-2" {
		t.Fatalf("after the interrupt the base is %+v, want tree-2 for %s", base, ref)
	}
}

func TestAnInterruptDuringTheSnapshotLeavesTheMessagesBehindItUnlessItCancelsTheQueue(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel %v", cancel), func(t *testing.T) {
			h, fake, snap, _ := snapHost(t)
			taking, release := blockSnapshots(t, snap)
			first := sendAsync(h.Conversation(), "first", harness.Queue)
			result(t, "the first snapshot", taking)
			second := sendAsync(h.Conversation(), "second", harness.Queue)
			time.Sleep(100 * time.Millisecond) // the second waits behind the first
			if err := h.Conversation().Interrupt(context.Background(), cancel); err != nil {
				t.Fatal(err)
			}
			release()
			if r := result(t, "the first Send", first); !errors.Is(r.err, errCut) {
				t.Fatalf("the first Send returned %v", r.err)
			}
			b := result(t, "the second Send", second)
			sends := calledWith(fake, harness.CallSend)
			if cancel {
				if !errors.Is(b.err, errDropped) || len(sends) != 0 {
					t.Fatalf("the second Send returned %v and the harness got %+v, want it dropped with the queue", b.err, sends)
				}
				return
			}
			// Left as it was, the second message now begins from idle
			// and takes its turn's base.
			if b.err != nil || len(sends) != 1 || sends[0].Input.Text != "second" {
				t.Fatalf("the second Send returned %v and the harness got %+v", b.err, sends)
			}
			if base := turnBase(t, h); base == nil || base.Ref != b.ref || base.Tree != "tree-2" {
				t.Fatalf("the base is %+v, want tree-2 for %s", base, b.ref)
			}
		})
	}
}

func TestASnapshotStuckPastItsBoundIsNotStartedAgainUntilItEnds(t *testing.T) {
	h, fake, snap, logs := snapHost(t)
	ctx := context.Background()
	gate := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	t.Cleanup(release)
	// The first snapshot is held up where no context reaches, as in a
	// filesystem call that hangs.
	snap.fn = func(_ context.Context, n int) (string, error) {
		if n == 1 {
			<-gate
		}
		return fmt.Sprintf("tree-%d", n), nil
	}
	ref, err := h.Conversation().Send(ctx, harness.Input{Text: "first"})
	if err != nil {
		t.Fatal(err)
	}
	runTurn(t, h, fake, "t1", ref)

	began := time.Now()
	ref2, err := h.Conversation().Send(ctx, harness.Input{Text: "second"})
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(began); took > snapshotWait/2 {
		t.Fatalf("the second message waited %v for a snapshot behind a stuck one", took)
	}
	if dirs, _ := snap.calls(); len(dirs) != 1 {
		t.Fatalf("%d snapshots were started while the first was stuck", len(dirs))
	}
	if !logs.find("the one before has not ended") {
		t.Fatal("the skipped snapshot was not logged")
	}
	runTurn(t, h, fake, "t2", ref2)

	// Once the stuck one has ended, snapshots are taken again.
	release()
	waitFor(t, "the end of the stuck snapshot", func() bool { return !h.snapBusy.Load() })
	ref3, err := h.Conversation().Send(ctx, harness.Input{Text: "third"})
	if err != nil {
		t.Fatal(err)
	}
	if base := turnBase(t, h); base == nil || base.Ref != ref3 || base.Tree != "tree-2" {
		t.Fatalf("the base is %+v, want tree-2 for %s", base, ref3)
	}
}

func TestASlashCommandTypedAsAMessageTakesNoSnapshotOnClaude(t *testing.T) {
	ctx := context.Background()
	h, fake, snap, _ := snapHostOn(t, harness.Claude)
	// The composer sends a slash command of the harness as a message.
	if _, err := h.Conversation().Send(ctx, harness.Input{Text: "/review main"}); err != nil {
		t.Fatal(err)
	}
	if dirs, _ := snap.calls(); len(dirs) != 0 || turnBase(t, h) != nil {
		t.Fatalf("a typed slash command took %d snapshots and left the base %+v", len(dirs), turnBase(t, h))
	}
	if got := calledWith(fake, harness.CallSend); len(got) != 1 || got[0].Input.Text != "/review main" {
		t.Fatalf("the harness got %+v", got)
	}

	// Codex has no slash commands: there the same text is a prompt.
	h, _, snap, _ = snapHostOn(t, harness.Codex)
	ref, err := h.Conversation().Send(ctx, harness.Input{Text: "/review main"})
	if err != nil {
		t.Fatal(err)
	}
	if base := turnBase(t, h); base == nil || base.Ref != ref {
		t.Fatalf("a codex prompt that begins with a slash left the base %+v", base)
	}
}

func TestADirectoryReachedThroughALinkIsInTheWorktreeTheLinkLeadsInto(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "repo", "sub")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "repo", ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	// The link lies outside the repository, as a shell's logical working
	// directory may spell it.
	alias := filepath.Join(root, "elsewhere", "alias")
	if err := os.MkdirAll(filepath.Dir(alias), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(sub, alias); err != nil {
		t.Fatal(err)
	}
	if !inWorktree(alias) {
		t.Fatal("a link to a directory of a worktree is not in it")
	}
	// A link that leads out of a worktree is out of it, as for git.
	outside := filepath.Join(root, "outside")
	if err := os.Mkdir(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(sub, "out")); err != nil {
		t.Fatal(err)
	}
	if inWorktree(filepath.Join(sub, "out")) {
		t.Fatal("a link from a worktree to a directory outside it is in it")
	}
}
