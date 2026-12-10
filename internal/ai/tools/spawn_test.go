package tools_test

// The tests of conversation_spawn, conversation_status and
// conversation_wait. They are of the external test package, so that the
// test binary can be the host of a spawned conversation (internal/ai/host
// imports this package, so the package's own tests cannot import it): the
// headless launcher starts this test binary as `<exe> ai host <id>` with
// testkit's variable naming helperChild, which runs a real host of the
// conversation, headless, whose harness is the fake codex (or claude) of
// scriptedDriver. Each child is a process of its own, as a spawned
// conversation is, with its own run file, endpoint and record in the
// state directory of the test.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"devtools/internal/ai/harness"
	"devtools/internal/ai/host"
	"devtools/internal/ai/index"
	"devtools/internal/ai/spawn"
	"devtools/internal/ai/store"
	"devtools/internal/ai/tools"
	"devtools/internal/ai/wire"
	"devtools/internal/platform"
	"devtools/internal/testkit"
)

// helperChild is the host of a spawned conversation, as `devtools ai host
// <id>` runs it: its arguments are ai, host and the id. It runs headless
// until its harness ends, a SIGTERM, or its idle time (childIdleVar, in
// milliseconds; two minutes when unset).
const helperChild = "ai-tools-child"

// childIdleVar holds the idle time of the helper's hosts.
const childIdleVar = "DEVTOOLS_TOOLS_TEST_IDLE_MS"

func init() { testkit.RegisterHelper(helperChild, runChild) }

func runChild(args []string) int {
	if len(args) != 3 || args[0] != "ai" || args[1] != "host" {
		fmt.Fprintln(os.Stderr, "usage: ai host <id>")
		return 2
	}
	d, err := store.Resolve()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	idle := 2 * time.Minute
	if ms, err := strconv.Atoi(os.Getenv(childIdleVar)); err == nil && ms > 0 {
		idle = time.Duration(ms) * time.Millisecond
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	h, err := host.Start(ctx, host.Options{
		ID: args[2], Resume: true, Headless: true, Dir: d, Machine: "child-box",
		Drivers: map[harness.Name]func([]string) harness.Driver{
			harness.Claude: func([]string) harness.Driver { return scriptedDriver{&harness.FakeDriver{Harness: harness.Claude}} },
			harness.Codex:  func([]string) harness.Driver { return scriptedDriver{&harness.FakeDriver{Harness: harness.Codex}} },
		},
		MCPCommand: "/opt/devtools-test/bin/devtools",
		IdleExit:   idle,
		Log:        func(format string, a ...any) { fmt.Fprintf(os.Stderr, format+"\n", a...) },
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	<-h.Done()
	return 0
}

// scriptedDriver is the fake harness of a spawned conversation: a fake
// driver whose sessions play each message as a script (script.play), so
// that a test steers a child in another process by what it sends.
type scriptedDriver struct{ *harness.FakeDriver }

func (d scriptedDriver) Start(ctx context.Context, sp harness.Spawner, o harness.Options) (harness.Session, error) {
	s, err := d.FakeDriver.Start(ctx, sp, o)
	if err != nil {
		return nil, err
	}
	return &script{Fake: s.(*harness.Fake)}, nil
}

// script is a session that plays every message it is sent.
type script struct{ *harness.Fake }

// Send sends in as the fake does and plays it on a goroutine of its own.
func (s *script) Send(ctx context.Context, in harness.Input) (harness.TurnRef, error) {
	ref, err := s.Fake.Send(ctx, in)
	if err == nil {
		go s.play(ref, in.Text)
	}
	return ref, err
}

// play plays a message as a turn of its own:
//
//	reply <ms> <text>   the turn starts, and after ms ends with text as its final answer
//	ask <ms> <text>     the turn starts, and after ms asks the question text
//	hold                the turn starts and runs until the conversation ends
func (s *script) play(ref harness.TurnRef, text string) {
	id := "t-" + string(ref)
	s.Push(harness.Event{Turn: &harness.Turn{ID: id, Ref: ref, Phase: harness.TurnStarted}})
	f := strings.SplitN(text, " ", 3)
	if len(f) != 3 {
		return
	}
	ms, _ := strconv.Atoi(f[1])
	time.Sleep(time.Duration(ms) * time.Millisecond)
	switch f[0] {
	case "reply":
		s.Push(harness.Event{Usage: &harness.Usage{In: 120, Out: 30}})
		s.Push(harness.Event{Item: &harness.Item{ID: id + "-a", Turn: id, Type: harness.ItemAgent, State: harness.ItemDone, Phase: harness.PhaseFinal, Text: f[2]}})
		s.Push(harness.Event{Turn: &harness.Turn{ID: id, Ref: ref, Phase: harness.TurnEnded, Status: harness.TurnOK}})
	case "ask":
		s.Push(harness.Event{Request: &harness.Request{ID: id + "-q", Kind: harness.RequestQuestion,
			Questions: []harness.Question{{ID: "q1", Text: f[2]}}}})
	}
}

// noThreads is a Codex source that cannot be asked.
type noThreads struct{}

func (noThreads) Open(context.Context, string) (index.CodexThreads, error) {
	return nil, errors.New("codex: not installed")
}

// spawnWorld is a machine for the spawn tools: a state directory short
// enough for sockets, a working directory of the caller, and tools whose
// headless launcher starts this test binary as helperChild. Every child
// still live is ended when the test ends.
type spawnWorld struct {
	t     *testing.T
	dir   store.Dir
	cwd   string
	clock atomic.Pointer[time.Time]
	tools *tools.Tools
	// caller is the conversation that spawns: a conversation of depth 1.
	caller tools.Caller
}

// testLimits are the limits of the tests unless one sets its own: the
// defaults, and a machine of 32.
var testLimits = spawn.Limits{Depth: spawn.DefaultDepth, Children: spawn.DefaultChildren, Machine: spawn.MachineCap, Rate: spawn.DefaultRate}

func newSpawnWorld(t *testing.T, extraEnv ...string) *spawnWorld {
	t.Helper()
	base := testkit.ShortTempDir(t)
	w := &spawnWorld{t: t, dir: store.At(filepath.Join(base, "ai")), cwd: filepath.Join(base, "work")}
	if err := os.MkdirAll(w.cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := w.dir.Make(); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(base, "home")
	argv, helper := testkit.HelperCommand(helperChild)
	env := append(append(helper, host.EnvInhibit+"=0", "GORACE=atexit_sleep_ms=0"), extraEnv...)
	w.tools = &tools.Tools{
		Index:    &index.Index{Dir: w.dir, Home: home, Codex: noThreads{}, Machine: "box-1"},
		Dir:      w.dir,
		Limits:   testLimits,
		Headless: spawn.Headless{Dir: w.dir, Exe: argv[0], Env: testkit.CleanEnv(home, env...)},
		Now:      w.now,
	}
	w.caller = tools.Caller{Conversation: store.NewID(), Cwd: w.cwd, Depth: 1}
	t.Cleanup(w.tools.Close)
	t.Cleanup(w.endChildren)
	return w
}

// now is the clock of the tools: the time set, else the time now.
func (w *spawnWorld) now() time.Time {
	if c := w.clock.Load(); c != nil {
		return *c
	}
	return time.Now()
}

// run runs the tool for the world's caller with the arguments, a JSON
// text, and returns the result's value as JSON.
func (w *spawnWorld) run(name, args string) (map[string]any, tools.Result, error) {
	return w.runCtx(context.Background(), w.caller, name, args)
}

func (w *spawnWorld) runCtx(ctx context.Context, c tools.Caller, name, args string) (map[string]any, tools.Result, error) {
	res, err := w.tools.Run(ctx, c, name, json.RawMessage(args))
	if err != nil {
		return nil, res, err
	}
	b, err := json.Marshal(res.Value)
	if err != nil {
		w.t.Fatal(err)
	}
	var v map[string]any
	if err := json.Unmarshal(b, &v); err != nil {
		w.t.Fatal(err)
	}
	return v, res, nil
}

// spawned is a conversation a test spawned: its id and the turn its
// prompt started.
type spawned struct {
	id   string
	turn string
}

// spawn spawns a conversation on codex with the prompt, failing the test
// when the spawn fails.
func (w *spawnWorld) spawn(prompt string) spawned {
	w.t.Helper()
	args, _ := json.Marshal(map[string]any{"harness": "codex", "prompt": prompt})
	v, _, err := w.run(tools.NameSpawn, string(args))
	if err != nil {
		w.t.Fatalf("spawning %q: %v", prompt, err)
	}
	ref, _ := v["ref"].(map[string]any)
	id, _ := ref["id"].(string)
	turn, _ := v["turn"].(string)
	if id == "" || turn == "" {
		w.t.Fatalf("the spawn returned %v", v)
	}
	return spawned{id: id, turn: turn}
}

// refArg is the ref of the conversation id as the tools take it.
func refArg(id string) string { return `{"source":"devtools","id":"` + id + `"}` }

// send sends text to the conversation id over its endpoint, as a view
// does, and returns the ref of its turn.
func (w *spawnWorld) send(id, text string) harness.TurnRef {
	w.t.Helper()
	socket, ok := w.dir.Live(id)
	if !ok {
		w.t.Fatalf("the conversation %s has no live endpoint", id)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := wire.Dial(ctx, socket)
	if err != nil {
		w.t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Hello(ctx); err != nil {
		w.t.Fatal(err)
	}
	ref, err := c.Send(ctx, harness.Input{Text: text})
	if err != nil {
		w.t.Fatal(err)
	}
	return ref
}

// live reports whether a host of the conversation id runs.
func (w *spawnWorld) live(id string) bool {
	_, ok := w.dir.LiveRun(id)
	return ok
}

// end ends the host of the conversation id with SIGTERM and waits, at
// most ten seconds, for it to be gone.
func (w *spawnWorld) end(id string) {
	w.t.Helper()
	r, ok := w.dir.LiveRun(id)
	if !ok {
		return
	}
	if !endHost(r) {
		w.t.Errorf("the host of %s did not end within 10s", id)
	}
}

// endChildren ends every host still live in the state directory.
func (w *spawnWorld) endChildren() {
	runs, _ := w.dir.Runs()
	var wg sync.WaitGroup
	for _, r := range runs {
		if r.Pid == os.Getpid() {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if !endHost(r) {
				w.t.Errorf("the host of %s did not end within 10s", r.ID)
			}
		}()
	}
	wg.Wait()
}

// endHost sends the host of r SIGTERM, then SIGKILL after five seconds,
// and reports whether it was gone within ten. A host is gone when its pid
// no longer has the start time the run file recorded.
func endHost(r store.Run) bool {
	alive := func() bool {
		start, err := platform.StartTime(r.Pid)
		return err == nil && start == r.HostStart
	}
	if r.HostStart == 0 || !alive() {
		return true
	}
	syscall.Kill(r.Pid, syscall.SIGTERM)
	for i := 0; i < 1000; i++ {
		if !alive() {
			return true
		}
		if i == 500 {
			syscall.Kill(r.Pid, syscall.SIGKILL)
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

// fakeLauncher is a launcher that opens nothing: ready is what Ready
// returns, and every Launch succeeds without starting a host. It counts
// the calls of both.
type fakeLauncher struct {
	ready    error
	readies  atomic.Int32
	launches atomic.Int32
}

func (*fakeLauncher) Name() string { return "fake-launcher" }

func (f *fakeLauncher) Ready(context.Context, store.Dir) error {
	f.readies.Add(1)
	return f.ready
}

func (f *fakeLauncher) Launch(context.Context, store.Dir, string, string, spawn.Placement) (string, error) {
	f.launches.Add(1)
	return "", nil
}

// specs are the ids of the spawn specs in the state directory.
func (w *spawnWorld) specs() []string {
	w.t.Helper()
	list, err := w.dir.SpawnSpecs()
	if err != nil {
		w.t.Fatal(err)
	}
	var ids []string
	for _, p := range list {
		ids = append(ids, p.ID)
	}
	return ids
}

func TestTheSpawnStatusAndWaitInputsRefuseUnknownFieldsNullsAndAmbiguousCombinations(t *testing.T) {
	w := newSpawnWorld(t)
	launcher := &fakeLauncher{}
	w.tools.Headless = launcher
	id := store.NewID()
	ref := refArg(id)
	for _, c := range []struct{ name, args string }{
		// Unknown fields, in any case, and nulls.
		{tools.NameSpawn, `{"harness":"codex","prompt":"x","worktree":{}}`},
		{tools.NameSpawn, `{"Harness":"codex","prompt":"x"}`},
		{tools.NameSpawn, `{"harness":"codex","prompt":"x","model":null}`},
		{tools.NameStatus, `{"ref":` + ref + `,"wait":true}`},
		{tools.NameStatus, `{"ref":{"source":"devtools","id":"` + id + `","machine":"x"}}`},
		{tools.NameStatus, `{"ref":` + ref + `,"turn":null}`},
		{tools.NameWait, `{"refs":[` + ref + `],"until":"done","timeout_s":5,"poll":1}`},
		{tools.NameWait, `{"refs":null,"until":"done","timeout_s":5}`},
		// Required fields left out, and values of the wrong type.
		{tools.NameSpawn, `{"prompt":"x"}`},
		{tools.NameSpawn, `{"harness":"codex"}`},
		{tools.NameSpawn, `{"harness":"codex","prompt":"   "}`},
		{tools.NameStatus, `{}`},
		{tools.NameWait, `{"refs":[` + ref + `],"timeout_s":5}`},
		{tools.NameWait, `{"refs":[` + ref + `],"until":"done"}`},
		{tools.NameWait, `{"refs":[` + ref + `],"until":"done","timeout_s":"5"}`},
		// An unknown harness or placement, and texts that cannot be a model,
		// an effort or a title.
		{tools.NameSpawn, `{"harness":"gemini","prompt":"x"}`},
		{tools.NameSpawn, `{"harness":"codex","prompt":"x","placement":"window"}`},
		{tools.NameSpawn, `{"harness":"codex","prompt":"x","placement":""}`},
		{tools.NameSpawn, `{"harness":"codex","prompt":"x","model":""}`},
		{tools.NameSpawn, `{"harness":"codex","prompt":"x","effort":"high\nlow"}`},
		{tools.NameSpawn, `{"harness":"codex","prompt":"x","title":"` + strings.Repeat("t", 201) + `"}`},
		// Refs of other sources, or ids that are none.
		{tools.NameStatus, `{"ref":{"source":"claude","id":"` + id + `"}}`},
		{tools.NameStatus, `{"ref":{"source":"devtools","id":"../x"}}`},
		{tools.NameWait, `{"refs":[{"source":"codex","id":"t"}],"until":"done","timeout_s":5}`},
		// A turn with several refs, a ref given twice, no refs or too many.
		{tools.NameWait, `{"refs":[` + ref + `,` + refArg(store.NewID()) + `],"turn":"turn-2","until":"done","timeout_s":5}`},
		{tools.NameWait, `{"refs":[` + ref + `,` + ref + `],"until":"done","timeout_s":5}`},
		{tools.NameWait, `{"refs":[],"until":"done","timeout_s":5}`},
		{tools.NameWait, `{"refs":[` + strings.Repeat(ref+",", 16) + ref + `],"until":"done","timeout_s":5}`},
		// A timeout out of range, an unknown condition, an empty turn.
		{tools.NameWait, `{"refs":[` + ref + `],"until":"done","timeout_s":0}`},
		{tools.NameWait, `{"refs":[` + ref + `],"until":"done","timeout_s":601}`},
		{tools.NameWait, `{"refs":[` + ref + `],"until":"all","timeout_s":5}`},
		{tools.NameWait, `{"refs":[` + ref + `],"turn":"","until":"done","timeout_s":5}`},
		{tools.NameStatus, `{"ref":` + ref + `,"turn":""}`},
	} {
		if _, _, err := w.run(c.name, c.args); !errors.Is(err, tools.ErrBadArguments) {
			t.Errorf("%s %s = %v, want ErrBadArguments", c.name, c.args, err)
		}
	}
	// Nothing was asked, written or launched for any of them.
	if n := launcher.readies.Load() + launcher.launches.Load(); n != 0 {
		t.Errorf("the refused spawns asked the launcher %d times", n)
	}
	if specs := w.specs(); len(specs) != 0 {
		t.Errorf("the refused spawns wrote the specs %v", specs)
	}
	// A turn with one ref is no ambiguity: the wait goes on to look for
	// the conversation, which there is not.
	if _, _, err := w.run(tools.NameWait, `{"refs":[`+ref+`],"turn":"turn-2","until":"done","timeout_s":5}`); err == nil ||
		errors.Is(err, tools.ErrBadArguments) || !strings.Contains(err.Error(), "no conversation") {
		t.Errorf("a wait for a conversation that does not exist = %v", err)
	}
}

func TestASpawnReturnsTheRefAndTheTurnTheChildStarted(t *testing.T) {
	w := newSpawnWorld(t)
	v, res, err := w.run(tools.NameSpawn, `{"harness":"codex","prompt":"reply 0 parsed","model":"gpt-6-sol","effort":"high","title":"fix the parser"}`)
	if err != nil {
		t.Fatal(err)
	}
	ref, _ := v["ref"].(map[string]any)
	id, _ := ref["id"].(string)
	if ref["source"] != "devtools" || !store.Valid(id) || v["pane"] != "" || v["launcher"] != "headless" ||
		v["machine"] != "box-1" || v["harness"] != "codex" || v["depth"] != float64(2) {
		t.Fatalf("the spawn returned %v", v)
	}
	if !strings.Contains(res.Text, id) || !strings.Contains(res.Text, "box-1") {
		t.Errorf("the spawn's text does not name the conversation and the machine:\n%s", res.Text)
	}
	// The child took its spec and recorded its parent, its depth, its
	// directory and the turn of its prompt, which the spawn returned.
	rec, err := w.dir.ReadRecord(id)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Origin != store.OriginSpawn || rec.Parent != w.caller.Conversation || rec.Depth != 2 || rec.Cwd != w.cwd ||
		rec.Title != "fix the parser" || len(rec.Segments) != 1 || rec.Segments[0].Harness != harness.Codex || rec.Segments[0].Model != "gpt-6-sol" {
		t.Fatalf("the child's record says %+v", rec)
	}
	if rec.SpawnTurn == "" || v["turn"] != string(rec.SpawnTurn) {
		t.Fatalf("the spawn returned the turn %v, the child records %q", v["turn"], rec.SpawnTurn)
	}
	if specs := w.specs(); len(specs) != 0 {
		t.Errorf("the specs %v are left after the spawn", specs)
	}
	if !w.live(id) {
		t.Fatal("the spawned conversation is not live")
	}
	// The child counts as the caller's: its live children are one.
	if n, err := spawn.LiveChildren(w.dir, w.caller.Conversation); err != nil || n != 1 {
		t.Fatalf("the caller has %d live children (%v), want 1", n, err)
	}
}

func TestASpawnBeyondTheDepthLimitIsRefused(t *testing.T) {
	w := newSpawnWorld(t)
	launcher := &fakeLauncher{}
	w.tools.Headless = launcher
	w.tools.Limits.Depth = 3
	deep := w.caller
	deep.Depth = 3
	_, _, err := w.runCtx(context.Background(), deep, tools.NameSpawn, `{"harness":"claude","prompt":"reply 0 x"}`)
	if !errors.Is(err, spawn.ErrDepth) || !strings.Contains(err.Error(), "depth 4, at most 3") {
		t.Fatalf("a spawn at depth 4 of at most 3 = %v, want ErrDepth", err)
	}
	if n := launcher.readies.Load(); n != 0 || len(w.specs()) != 0 {
		t.Fatalf("the refused spawn asked the launcher %d times and wrote the specs %v", n, w.specs())
	}
	// One less deep is not refused for its depth: it goes on to the
	// launcher, which here opens nothing.
	w.tools.ReadyWait = 100 * time.Millisecond
	deep.Depth = 2
	if _, _, err := w.runCtx(context.Background(), deep, tools.NameSpawn, `{"harness":"claude","prompt":"reply 0 x"}`); errors.Is(err, spawn.ErrDepth) || launcher.launches.Load() != 1 {
		t.Fatalf("a spawn at depth 3 of at most 3 = %v, launched %d times", err, launcher.launches.Load())
	}
}

func TestASpawnBeyondTheChildLimitIsRefused(t *testing.T) {
	w := newSpawnWorld(t)
	w.tools.Limits.Children = 1
	first := w.spawn("hold")
	_, _, err := w.run(tools.NameSpawn, `{"harness":"codex","prompt":"hold"}`)
	if !errors.Is(err, spawn.ErrChildren) || !strings.Contains(err.Error(), "1 live, at most 1") {
		t.Fatalf("a second child of at most 1 = %v, want ErrChildren", err)
	}
	if specs := w.specs(); len(specs) != 0 {
		t.Fatalf("the refused spawn wrote the specs %v", specs)
	}
	// Another conversation's children do not count against this one's.
	other := w.caller
	other.Conversation = store.NewID()
	launcher := &fakeLauncher{}
	w.tools.Headless, w.tools.ReadyWait = launcher, 100*time.Millisecond
	if _, _, err := w.runCtx(context.Background(), other, tools.NameSpawn, `{"harness":"codex","prompt":"hold"}`); errors.Is(err, spawn.ErrChildren) || launcher.launches.Load() != 1 {
		t.Fatalf("another conversation's spawn = %v, launched %d times", err, launcher.launches.Load())
	}
	// Once the child has ended, the caller may spawn again.
	w.end(first.id)
	launcher.launches.Store(0)
	if _, _, err := w.run(tools.NameSpawn, `{"harness":"codex","prompt":"hold"}`); errors.Is(err, spawn.ErrChildren) || launcher.launches.Load() != 1 {
		t.Fatalf("a spawn after the child ended = %v, launched %d times", err, launcher.launches.Load())
	}
}

func TestASpawnBeyondTheMachineQuotaIsRefusedAndWritesNoSpec(t *testing.T) {
	w := newSpawnWorld(t)
	launcher := &fakeLauncher{}
	w.tools.Headless = launcher
	w.tools.Limits.Machine = 1
	// Another conversation's spawn about to start holds the one place.
	held := &store.SpawnSpec{
		ID: store.NewID(), Parent: store.NewID(), Depth: 1, Harness: harness.Claude,
		Prompt: "hold", Cwd: w.cwd, Created: time.Now().UTC(),
	}
	if err := spawn.Reserve(w.dir, w.tools.Limits, held); err != nil {
		t.Fatal(err)
	}
	_, _, err := w.run(tools.NameSpawn, `{"harness":"codex","prompt":"hold"}`)
	if !errors.Is(err, spawn.ErrMachineLimit) {
		t.Fatalf("a spawn beyond the machine's quota = %v, want ErrMachineLimit", err)
	}
	if specs := w.specs(); len(specs) != 1 || specs[0] != held.ID {
		t.Fatalf("the specs are %v, want only the one that holds the place", specs)
	}
	if n := launcher.launches.Load(); n != 0 {
		t.Fatalf("the refused spawn launched %d times", n)
	}
	// An external caller is held to the machine's quota too.
	external := tools.Caller{Cwd: w.cwd}
	if _, _, err := w.runCtx(context.Background(), external, tools.NameSpawn, `{"harness":"codex","prompt":"hold"}`); !errors.Is(err, spawn.ErrMachineLimit) {
		t.Fatalf("an external caller's spawn beyond the quota = %v, want ErrMachineLimit", err)
	}
}

func TestTheEleventhSpawnInAMinuteIsRefused(t *testing.T) {
	w := newSpawnWorld(t)
	// The launcher refuses every spawn at once, after the limits: a
	// spawn that fails counts against the rate as one that succeeds, so
	// that a caller retrying a failing spawn is held to it too.
	launcher := &fakeLauncher{ready: errors.New("no room")}
	w.tools.Headless = launcher
	at := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	w.clock.Store(&at)
	for i := range 10 {
		next := at.Add(time.Duration(i) * 5 * time.Second)
		w.clock.Store(&next)
		if _, _, err := w.run(tools.NameSpawn, `{"harness":"codex","prompt":"hold"}`); err == nil || errors.Is(err, spawn.ErrRate) {
			t.Fatalf("spawn %d = %v, want the launcher's refusal", i+1, err)
		}
	}
	_, _, err := w.run(tools.NameSpawn, `{"harness":"codex","prompt":"hold"}`)
	if !errors.Is(err, spawn.ErrRate) || !strings.Contains(err.Error(), "10 a minute; the next in 15s") {
		t.Fatalf("the eleventh spawn in a minute = %v, want ErrRate", err)
	}
	if n := launcher.readies.Load(); n != 10 {
		t.Fatalf("the launcher was asked %d times, want 10: the eleventh spawn must not reach it", n)
	}
	// A new host of the same conversation, with Tools of its own, is held
	// to the same window: the times are kept in the state directory, not
	// in the host that spawned.
	resumed := &tools.Tools{Index: w.tools.Index, Dir: w.dir, Limits: testLimits, Headless: launcher, Now: w.now}
	t.Cleanup(resumed.Close)
	if _, err := resumed.Run(context.Background(), w.caller, tools.NameSpawn, json.RawMessage(`{"harness":"codex","prompt":"hold"}`)); !errors.Is(err, spawn.ErrRate) {
		t.Fatalf("the eleventh spawn in a minute from a new host = %v, want ErrRate", err)
	}
	// Another conversation has a rate of its own.
	other := w.caller
	other.Conversation = store.NewID()
	if _, _, err := w.runCtx(context.Background(), other, tools.NameSpawn, `{"harness":"codex","prompt":"hold"}`); errors.Is(err, spawn.ErrRate) {
		t.Fatalf("another conversation's first spawn = %v", err)
	}
	// A minute after the first spawn its place in the window is free.
	later := at.Add(time.Minute)
	w.clock.Store(&later)
	if _, _, err := w.run(tools.NameSpawn, `{"harness":"codex","prompt":"hold"}`); err == nil || errors.Is(err, spawn.ErrRate) {
		t.Fatalf("a spawn a minute after the first = %v, want the launcher's refusal", err)
	}
}

// claimingLauncher is a launcher whose child takes its spec and writes
// its record, as a host does, and then never answers: a harness that is
// still starting when the spawner gives up.
type claimingLauncher struct{ d store.Dir }

func (*claimingLauncher) Name() string                           { return "claiming-launcher" }
func (*claimingLauncher) Ready(context.Context, store.Dir) error { return nil }

func (l *claimingLauncher) Launch(_ context.Context, _ store.Dir, _, id string, _ spawn.Placement) (string, error) {
	_, err := spawn.Claim(l.d, id, func(s *store.SpawnSpec) error {
		return l.d.WriteRecord(&store.Record{ID: id, Origin: store.OriginSpawn, Parent: s.Parent, Depth: s.Depth, Created: time.Now(), Updated: time.Now()})
	})
	return "", err
}

func TestAChildThatTookItsSpecButDidNotAnswerIsReportedAsUncertainWithItsRef(t *testing.T) {
	w := newSpawnWorld(t)
	w.tools.Headless = &claimingLauncher{d: w.dir}
	w.tools.ReadyWait = 300 * time.Millisecond
	_, _, err := w.run(tools.NameSpawn, `{"harness":"codex","prompt":"hold"}`)
	var u *spawn.UncertainError
	if !errors.As(err, &u) || !errors.Is(err, spawn.ErrNotReady) {
		t.Fatalf("a spawn whose child took its spec and never answered = %v, want *spawn.UncertainError", err)
	}
	if !strings.Contains(err.Error(), refArg(u.ID)) || !strings.Contains(err.Error(), "conversation_status") {
		t.Fatalf("the error does not give the child's ref %s and how to look at it: %v", refArg(u.ID), err)
	}
}

func TestAChildWhoseReadinessTimesOutIsReportedAndItsSpecRemoved(t *testing.T) {
	w := newSpawnWorld(t)
	launcher := &fakeLauncher{}
	w.tools.Headless = launcher
	w.tools.ReadyWait = 300 * time.Millisecond
	began := time.Now()
	_, _, err := w.run(tools.NameSpawn, `{"harness":"codex","prompt":"hold"}`)
	if !errors.Is(err, spawn.ErrNotReady) || !strings.Contains(err.Error(), "fake-launcher") {
		t.Fatalf("a spawn whose child never answers = %v, want ErrNotReady naming the launcher", err)
	}
	if took := time.Since(began); took < 300*time.Millisecond || took > 5*time.Second {
		t.Errorf("the spawn gave up after %v, want the ready wait of 300ms", took)
	}
	if launcher.launches.Load() != 1 {
		t.Fatalf("the launcher launched %d times", launcher.launches.Load())
	}
	if specs := w.specs(); len(specs) != 0 {
		t.Fatalf("the spec of the child that never answered is left: %v", specs)
	}
}
