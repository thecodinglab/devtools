package host

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/spawn"
	"devtools/internal/ai/store"
	"devtools/internal/ai/wire"
	"devtools/internal/platform"
)

// spawnSpec writes the spawn spec of a new conversation of o's state
// directory, as a spawner does (without the quota, which spawn.Reserve
// adds), and makes o the start a launcher gives the host: a resume of the
// spec's id. It returns the spec.
func spawnSpec(t *testing.T, o *Options, name harness.Name, prompt string) *store.SpawnSpec {
	t.Helper()
	s := &store.SpawnSpec{
		ID: store.NewID(), Parent: store.NewID(), Depth: 2, Harness: name,
		Model: "spawned-model", Effort: "high", Prompt: prompt, Title: "fix the parser",
		Cwd: t.TempDir(), Placement: store.PlacementTab, Created: time.Now().UTC(),
	}
	if err := o.Dir.WriteSpawnSpec(s); err != nil {
		t.Fatal(err)
	}
	o.ID, o.Resume, o.Cwd = s.ID, true, ""
	return s
}

func TestASpawnSpecStartsANewConversationWithParentDepthAndOriginSpawn(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	spec := spawnSpec(t, &o, harness.Codex, "look at the parser")
	h := start(t, o)
	if h.ID() != spec.ID {
		t.Fatalf("the host runs %s, want the spec's %s", h.ID(), spec.ID)
	}
	rec, err := o.Dir.ReadRecord(spec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Origin != store.OriginSpawn || rec.Parent != spec.Parent || rec.Depth != spec.Depth ||
		rec.Cwd != spec.Cwd || rec.Title != spec.Title || rec.Machine != "test" || rec.EndpointGen != h.Gen() {
		t.Fatalf("the record says %+v", rec)
	}
	if len(rec.Segments) != 1 || rec.Segments[0].Harness != harness.Codex || rec.Segments[0].Model != spec.Model {
		t.Fatalf("the record's segments are %+v", rec.Segments)
	}
	// The harness of the spec, started anew in its directory with its
	// model and effort; claude was never started.
	if n := len(f.claude.Options()); n != 0 {
		t.Fatalf("claude was started %d times", n)
	}
	got := lastOptions(t, f.codex)
	if got.Resume != "" || got.Cwd != spec.Cwd || got.Model != spec.Model || got.Effort != spec.Effort {
		t.Fatalf("codex started with %+v", got)
	}
	if s := h.Conversation().Snapshot(); s.Title != spec.Title || s.ID != spec.ID {
		t.Fatalf("the snapshot says the title %q and the id %s", s.Title, s.ID)
	}
	// The run file counts the host as live, so the quota counts it.
	if r, ok := o.Dir.LiveRun(spec.ID); !ok || r.Socket != h.Socket() {
		t.Fatalf("the live run of the spawned conversation is %+v, %v", r, ok)
	}
}

func TestTheSpecIsRemovedOnceTaken(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	spec := spawnSpec(t, &o, harness.Claude, "look at the parser")
	h := start(t, o)
	if _, err := o.Dir.ReadSpawnSpec(spec.ID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the spec is still there: %v", err)
	}
	stop(t, h)

	// A second host of the id resumes the record; it sends no prompt.
	resumed := start(t, o)
	if fakes := f.claude.Started(); len(fakes) != 2 {
		t.Fatalf("claude was started %d times", len(fakes))
	}
	for _, c := range lastFake(t, f.claude).Calls() {
		if c.Method == harness.CallSend {
			t.Fatalf("the resumed host sent %q", c.Input.Text)
		}
	}
	if rec, err := o.Dir.ReadRecord(spec.ID); err != nil || rec.Origin != store.OriginSpawn || rec.Parent != spec.Parent {
		t.Fatalf("the resumed record says %+v (%v)", rec, err)
	}
	stop(t, resumed)

	// An id with neither a record nor a spec is no conversation.
	none := o
	none.ID = store.NewID()
	if _, err := Start(context.Background(), none); !errors.Is(err, ErrNoRecord) {
		t.Fatalf("a resume of an id without a record or a spec = %v, want ErrNoRecord", err)
	}

	// A spec that is not valid is removed all the same, and nothing starts.
	bad := o
	bad.ID = store.NewID()
	if err := os.MkdirAll(o.Dir.Spawn(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(o.Dir.SpawnSpecPath(bad.ID), []byte(`{"id":"`+bad.ID+`","depth":99}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Start(context.Background(), bad); err == nil || !errors.Is(err, store.ErrInvalidSpawnSpec) {
		t.Fatalf("a start from an invalid spec = %v", err)
	}
	if _, err := os.Lstat(o.Dir.SpawnSpecPath(bad.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the invalid spec is still there")
	}
	if _, err := o.Dir.ReadRecord(bad.ID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an invalid spec left a record: %v", err)
	}
}

func TestResumingAStoppedSpawnedConversationTakesAPlaceOfTheQuota(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	o.Limits = spawn.Limits{Depth: spawn.DefaultDepth, Children: spawn.DefaultChildren, Machine: 1, Rate: spawn.DefaultRate}
	// A is spawned and its host stops: its place goes back to the machine.
	a := spawnSpec(t, &o, harness.Claude, "look at the parser")
	stop(t, start(t, o))

	// B, spawned by another conversation, takes the machine's one place
	// meanwhile: a live host of a record of origin spawn.
	b := startLeftover(t)
	bStart, err := platform.StartTime(b.Pid())
	if err != nil {
		t.Fatal(err)
	}
	bID := store.NewID()
	rec := &store.Record{ID: bID, Origin: store.OriginSpawn, Parent: store.NewID(), Depth: 1, Created: time.Now(), Updated: time.Now()}
	if err := o.Dir.WriteRecord(rec); err != nil {
		t.Fatal(err)
	}
	if err := o.Dir.WriteRunFile(b.Pid(), store.RunFile{ID: bID, HostStart: bStart}); err != nil {
		t.Fatal(err)
	}
	before, err := o.Dir.ReadRecord(a.ID)
	if err != nil {
		t.Fatal(err)
	}

	// Resuming A would make two spawned conversations live on a machine
	// of one: it is refused, and A publishes no run file.
	if h, err := Start(context.Background(), o); !errors.Is(err, spawn.ErrMachineLimit) {
		if err == nil {
			stop(t, h)
		}
		t.Fatalf("resuming A with the machine's place taken = %v, want ErrMachineLimit", err)
	}
	if _, ok := o.Dir.LiveRun(a.ID); ok {
		t.Fatal("the refused resume left a live run file")
	}
	if runs, _ := o.Dir.RunFiles(a.ID); len(runs) != 0 {
		t.Fatalf("the refused resume left run files %+v", runs)
	}
	if rec, err := o.Dir.ReadRecord(a.ID); err != nil || rec.EndpointGen != before.EndpointGen {
		t.Fatalf("the refused resume wrote the record: %+v, %v", rec, err)
	}

	// The per-parent limit holds a resume too: with room on the machine
	// but A's parent at its one child, A stays stopped.
	o.Limits.Machine, o.Limits.Children = 4, 1
	sibling := store.NewID()
	rec = &store.Record{ID: sibling, Origin: store.OriginSpawn, Parent: a.Parent, Depth: 1, Created: time.Now(), Updated: time.Now()}
	if err := o.Dir.WriteRecord(rec); err != nil {
		t.Fatal(err)
	}
	if err := o.Dir.WriteRunFile(b.Pid(), store.RunFile{ID: sibling, HostStart: bStart}); err != nil {
		t.Fatal(err)
	}
	if h, err := Start(context.Background(), o); !errors.Is(err, spawn.ErrChildren) {
		if err == nil {
			stop(t, h)
		}
		t.Fatalf("resuming A with its parent's children full = %v, want ErrChildren", err)
	}

	// Once that place is free again, A resumes and holds it.
	if err := o.Dir.RemoveRunFile(b.Pid()); err != nil {
		t.Fatal(err)
	}
	o.Limits.Machine = 1
	h := start(t, o)
	if r, ok := o.Dir.LiveRun(a.ID); !ok || r.Socket != h.Socket() {
		t.Fatalf("the resumed A has the live run %+v, %v", r, ok)
	}
	if n, err := spawn.LiveChildren(o.Dir, a.Parent); err != nil || n != 1 {
		t.Fatalf("A's parent has %d live children (%v), want A", n, err)
	}
}

func TestTheSpecsPromptIsTheFirstTurnAndItsRefIsInTheWelcomeAndTheRecord(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	spec := spawnSpec(t, &o, harness.Claude, "look at the parser\nand fix it")
	h := start(t, o)

	calls := lastFake(t, f.claude).Calls()
	if len(calls) == 0 || calls[0].Method != harness.CallSend || calls[0].Input.Text != spec.Prompt {
		t.Fatalf("the harness's first call was %+v, want the spec's prompt", calls)
	}
	ref := calls[0].Ref
	if ref == "" || h.SpawnTurn() != ref {
		t.Fatalf("the spawn's turn is %q, the prompt's ref %q", h.SpawnTurn(), ref)
	}
	rec, err := o.Dir.ReadRecord(spec.ID)
	if err != nil || rec.SpawnTurn != ref {
		t.Fatalf("the record's spawn turn is %q (%v), want %q", rec.SpawnTurn, err, ref)
	}
	// The spec's title stays the title; the prompt does not replace it.
	if rec.Title != spec.Title {
		t.Fatalf("the title is %q", rec.Title)
	}
	welcome := func(h *Host) wire.Welcome {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		c, err := wire.Dial(ctx, h.Socket())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		w, err := c.Hello(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	if w := welcome(h); w.SpawnTurn != ref || w.Conversation != spec.ID {
		t.Fatalf("the welcome is %+v, want the spawn's turn %q", w, ref)
	}
	// The ledger answers for the turn: it waits for the harness.
	if st, err := h.Turn(context.Background(), ref); err != nil || st.Status != wire.TurnWorking {
		t.Fatalf("the spawn's turn stands %+v (%v), want working", st, err)
	}
	stop(t, h)

	// A later host of the conversation gives the same turn.
	resumed := start(t, o)
	if w := welcome(resumed); w.SpawnTurn != ref {
		t.Fatalf("the resumed host's welcome is %+v, want the spawn's turn %q", w, ref)
	}

	// A conversation a user started has none.
	plain := start(t, options(t, newFakes()))
	if w := welcome(plain); w.SpawnTurn != "" {
		t.Fatalf("the welcome of a conversation a user started has the spawn turn %q", w.SpawnTurn)
	}
}

// refusingDriver is a fake driver whose sessions refuse the first message.
type refusingDriver struct{ *harness.FakeDriver }

func (d refusingDriver) Start(ctx context.Context, sp harness.Spawner, o harness.Options) (harness.Session, error) {
	s, err := d.FakeDriver.Start(ctx, sp, o)
	if err == nil {
		s.(*harness.Fake).FailNext(harness.CallSend, errors.New("the harness's stdin is closed"))
	}
	return s, err
}

func TestASpawnedConversationWhosePromptIsRefusedDoesNotStart(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	o.Drivers = map[harness.Name]func([]string) harness.Driver{
		harness.Claude: func([]string) harness.Driver { return refusingDriver{f.claude} },
	}
	spec := spawnSpec(t, &o, harness.Claude, "look at the parser")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if h, err := Start(ctx, o); err == nil || h != nil {
		t.Fatalf("Start = %v, %v; want the refusal", h, err)
	}
	// The host stopped: its lock is free and its run file gone.
	if _, ok := o.Dir.LiveRun(spec.ID); ok {
		t.Fatal("the host of the refused prompt is still live")
	}
	l, err := o.Dir.LockWait(spec.ID, 0)
	if err != nil {
		t.Fatalf("the lock of the refused conversation: %v", err)
	}
	l.Release()
}

// slowDriver is a fake driver whose sessions take delay to start, as a
// harness that initialises slowly on a loaded machine.
type slowDriver struct {
	*harness.FakeDriver
	delay time.Duration
}

func (d slowDriver) Start(ctx context.Context, sp harness.Spawner, o harness.Options) (harness.Session, error) {
	time.Sleep(d.delay)
	return d.FakeDriver.Start(ctx, sp, o)
}

func TestASpawnedConversationWhoseSpawnerStoppedWaitingSendsNoPrompt(t *testing.T) {
	// The host takes its spec at once, then its harness takes longer to
	// start than its spawner waits, though well within the host's own
	// bound of a start. Its spawner has reported the spawn failed by then
	// and may spawn the task again: the late host must not work on it.
	f := newFakes()
	o := options(t, f)
	o.Drivers = map[harness.Name]func([]string) harness.Driver{
		harness.Claude: func([]string) harness.Driver { return slowDriver{f.claude, 400 * time.Millisecond} },
	}
	spec := spawnSpec(t, &o, harness.Claude, "look at the parser")
	spec.ReadyBy = time.Now().Add(150 * time.Millisecond).UTC()
	if err := o.Dir.WriteSpawnSpec(spec); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	h, err := Start(ctx, o)
	if h != nil {
		stop(t, h)
	}
	if !errors.Is(err, ErrSpawnTooLate) || h != nil {
		t.Fatalf("Start = %v (a host: %t); want ErrSpawnTooLate and no host", err, h != nil)
	}
	for _, c := range lastFake(t, f.claude).Calls() {
		if c.Method == harness.CallSend {
			t.Fatalf("the late host sent %q", c.Input.Text)
		}
	}
	if _, ok := o.Dir.LiveRun(spec.ID); ok {
		t.Fatal("the late host is still live")
	}
	if rec, err := o.Dir.ReadRecord(spec.ID); err != nil || rec.SpawnTurn != "" {
		t.Fatalf("the late host's record has the spawn turn %q (%v)", rec.SpawnTurn, err)
	}

	// A host that is in time sends its prompt, as one with no ReadyBy does.
	g := newFakes()
	o = options(t, g)
	spec = spawnSpec(t, &o, harness.Claude, "look at the parser")
	spec.ReadyBy = time.Now().Add(time.Minute).UTC()
	if err := o.Dir.WriteSpawnSpec(spec); err != nil {
		t.Fatal(err)
	}
	if h := start(t, o); h.SpawnTurn() == "" {
		t.Fatal("the host in time sent no prompt")
	}
}

func TestASpawnedClaudeConversationRunsWithStrictMCPConfig(t *testing.T) {
	opts, tr, _ := fakeHarness(t, harness.Claude, filepath.Join("..", "harness", "claude", "testdata", "text-turn.ndjson"), "")
	r := &recorder{}
	recording(r, nil)(&opts)
	cwd := opts.Cwd
	spec := spawnSpec(t, &opts, harness.Claude, firstMessage(t, tr))
	spec.Cwd = cwd // the directory of the fake's transcript
	if err := opts.Dir.WriteSpawnSpec(spec); err != nil {
		t.Fatal(err)
	}
	h := start(t, opts)
	// The prompt's turn runs to its end on the fake.
	waitFor(t, "the spawn's turn to end", func() bool {
		s := h.Conversation().Snapshot()
		return s.Status == conv.Idle && slices.ContainsFunc(s.Items, func(it harness.Item) bool { return it.Type == harness.ItemAgent })
	})
	s := r.only(t)
	if !slices.Contains(s.argv, "--strict-mcp-config") || s.config == "" {
		t.Fatalf("the spawned claude ran with %q, want --strict-mcp-config beside the --mcp-config", s.argv)
	}
}

func TestAUserStartedClaudeConversationKeepsTheUsersMCPServers(t *testing.T) {
	r := &recorder{}
	runFakeTurn(t, harness.Claude, filepath.Join("..", "harness", "claude", "testdata", "text-turn.ndjson"), recording(r, nil), "pong")
	s := r.only(t)
	if slices.Contains(s.argv, "--strict-mcp-config") || s.config == "" {
		t.Fatalf("a conversation the user started ran claude with %q", s.argv)
	}
}

func TestASpawnedConversationKeepsStrictMCPOnEveryStartOfItsHarness(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	spawnSpec(t, &o, harness.Claude, "look at the parser")
	h := start(t, o)
	c := h.Conversation()
	sub := c.Subscribe()
	defer sub.Close()
	first := lastFake(t, f.claude)
	ref := first.Calls()[0].Ref
	first.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnStarted}})
	first.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnEnded, Status: harness.TurnOK}})
	next(t, sub, "idle after the spawn's turn", func(ev conv.Event) bool { return ev.Kind == conv.KindStatus && ev.Status == conv.Idle })
	switchTo(t, h, conv.SwitchTo{Harness: harness.Codex})
	switchTo(t, h, conv.SwitchTo{Harness: harness.Claude})
	stop(t, h)
	start(t, o)
	for i, opt := range f.claude.Options() {
		if !opt.StrictMCP {
			t.Errorf("claude start %d of the spawned conversation ran without StrictMCP", i+1)
		}
	}
	if n := len(f.claude.Options()); n != 3 {
		t.Fatalf("claude was started %d times, want 3", n)
	}

	// A conversation the user started never runs strict.
	g := newFakes()
	start(t, options(t, g))
	if lastOptions(t, g.claude).StrictMCP {
		t.Fatal("a conversation the user started ran with StrictMCP")
	}
}
