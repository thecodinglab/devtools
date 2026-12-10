package host

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/store"
	"devtools/internal/testkit"
)

// The test binary is more programs besides the tests: the fakes of aitest
// when it is started as claude or codex, and the helpers below and in
// lifetime_test.go when testkit's variable names one.
func TestMain(m *testing.M) {
	if run, ok := aitest.Fakes()[filepath.Base(os.Args[0])]; ok {
		os.Exit(run(os.Args[1:]))
	}
	testkit.RegisterHelper(helperHarness, runHarness)
	testkit.RegisterHelper(helperHolder, runHolder)
	testkit.RegisterHelper(helperSleeper, runSleeper)
	testkit.RunHelper()
	os.Exit(m.Run())
}

// helperHarness is a harness left behind by a host that was killed: it
// reads its stdin to the end and then waits to be ended.
const helperHarness = "ai-host-harness"

func runHarness(args []string) int {
	io.Copy(io.Discard, os.Stdin)
	for {
		time.Sleep(time.Hour)
	}
}

// fakes holds the fake drivers of a host under test.
type fakes struct {
	claude, codex *harness.FakeDriver
}

func (f fakes) drivers() map[harness.Name]func([]string) harness.Driver {
	return map[harness.Name]func([]string) harness.Driver{
		harness.Claude: func([]string) harness.Driver { return f.claude },
		harness.Codex:  func([]string) harness.Driver { return f.codex },
	}
}

func newFakes() fakes {
	return fakes{claude: &harness.FakeDriver{Harness: harness.Claude}, codex: &harness.FakeDriver{Harness: harness.Codex}}
}

// shortDir returns a state directory under /tmp, short enough for the
// sockets of its run directory (macOS allows 103 bytes; t.TempDir lives
// under /var/folders).
func shortDir(t *testing.T) store.Dir {
	t.Helper()
	return store.At(filepath.Join(testkit.ShortTempDir(t), "ai"))
}

// options returns the options of a host under test: a short state
// directory, the fake drivers, signals the test sends, a clean
// environment and a working directory of its own.
func options(t *testing.T, f fakes) Options {
	t.Helper()
	return Options{
		Dir:     shortDir(t),
		Drivers: f.drivers(),
		Signals: make(chan os.Signal, 4),
		Env:     testkit.CleanEnv(t.TempDir()),
		Cwd:     t.TempDir(),
		Machine: "test",
		Log:     t.Logf,
	}
}

// start starts a host and stops it when the test ends.
func start(t *testing.T, o Options) *Host {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	h, err := Start(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stop(t, h) })
	return h
}

// stop stops h and waits at most five seconds for it.
func stop(t *testing.T, h *Host) {
	t.Helper()
	h.Stop()
	select {
	case <-h.Done():
	case <-time.After(5 * time.Second):
		t.Errorf("the host of %s did not stop within 5s", h.ID())
	}
}

// next returns the next event of sub that pred takes, failing the test
// when none comes within ten seconds.
func next(t *testing.T, sub *conv.Sub, what string, pred func(conv.Event) bool) conv.Event {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		ev, err := sub.Next(ctx)
		if err != nil {
			t.Fatalf("no event of %s: %v", what, err)
		}
		if pred(ev) {
			return ev
		}
	}
}

// turnEnded takes the end of a turn.
func turnEnded(ev conv.Event) bool {
	return ev.Harness != nil && ev.Harness.Turn != nil && ev.Harness.Turn.Phase == harness.TurnEnded
}

// waitFor polls cond every 5 ms for up to five seconds.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen within 5s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
