package host

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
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
	testkit.RegisterHelper(helperHeadless, runHeadless)
	testkit.RegisterHelper(helperClient, runClient)
	testkit.RunHelper()
	// No host of these tests holds the machine's sleep: those outside a
	// pane would start caffeinate or systemd-inhibit whenever a turn runs.
	// The tests of the lock inject a fake and turn it on again.
	os.Setenv(EnvInhibit, "0")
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

// testMCPCommand is the program of the devtools MCP server the hosts
// under test inject: a fixed path, so that the thread config of a codex
// transcript can name it. No harness of these tests starts it.
const testMCPCommand = "/opt/devtools-test/bin/devtools"

// bareConfig is the thread config of the codex recordings (effort low),
// made without the devtools MCP server, and injectedConfig the one a host
// sends: the server's command, arguments and tool timeout, and the names,
// never the values, of its variables.
const (
	bareConfig = `"config":{"features.default_mode_request_user_input":true,"tools.update_plan.enabled":true,` +
		`"model_reasoning_effort":"low"}`
	injectedConfig = `"config":{"features.default_mode_request_user_input":true,"tools.update_plan.enabled":true,` +
		`"model_reasoning_effort":"low",` +
		`"mcp_servers.devtools.command":"` + testMCPCommand + `","mcp_servers.devtools.args":["ai","mcp"],` +
		`"mcp_servers.devtools.tool_timeout_sec":900,` +
		`"mcp_servers.devtools.env_vars":["DEVTOOLS_AI_CONVERSATION","DEVTOOLS_AI_CRED","DEVTOOLS_AI_ENDPOINT","DEVTOOLS_AI_STATE"]}`
)

// withMCP returns a codex transcript with the bare thread config of every
// thread/start and thread/resume replaced by the one a host sends.
func withMCP(transcript string) string {
	return strings.ReplaceAll(transcript, bareConfig, injectedConfig)
}

// options returns the options of a host under test: a short state
// directory, the fake drivers, signals the test sends, a clean
// environment and a working directory of its own.
func options(t *testing.T, f fakes) Options {
	t.Helper()
	return Options{
		Dir:        shortDir(t),
		Drivers:    f.drivers(),
		Signals:    make(chan os.Signal, 4),
		Env:        testkit.CleanEnv(t.TempDir()),
		Cwd:        t.TempDir(),
		Machine:    "test",
		Log:        t.Logf,
		MCPCommand: testMCPCommand,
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
