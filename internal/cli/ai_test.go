package cli

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"devtools/internal/ai/store"
	"devtools/internal/testkit"
	"devtools/internal/ui"
)

// aiState points devtools ai at a state directory of the test's, short
// enough for the sockets of its run directory, and returns it.
func aiState(t *testing.T) store.Dir {
	t.Helper()
	d := store.At(filepath.Join(testkit.ShortTempDir(t), "ai"))
	if err := d.Make(); err != nil {
		t.Fatal(err)
	}
	t.Setenv(store.EnvState, d.Root())
	return d
}

// aiTerminalPTY makes a pty the terminal of the command.
func aiTerminalPTY(t *testing.T) {
	t.Helper()
	_, slave := testkit.OpenPTY(t, 80, 24)
	savedIn, savedOut := terminalIn, terminalOut
	terminalIn, terminalOut = slave, slave
	t.Cleanup(func() { terminalIn, terminalOut = savedIn, savedOut })
}

func TestAiResumeRefusesAnInvalidId(t *testing.T) {
	d := aiState(t)
	for _, id := range []string{"not-an-id", "../../etc/passwd", "0B1E5A8C-3F1D-4C2E-9A7B-1C2D3E4F5A6B"} {
		r := runCommand("ai", "resume", id)
		if r.code != 1 || strings.TrimSpace(r.stderr) != ui.AI("not-an-id", id) || r.stdout != "" {
			t.Errorf("ai resume %q = %d, stdout %q, stderr %q", id, r.code, r.stdout, r.stderr)
		}
	}
	// It refuses before it looks for a terminal or a conversation: nothing
	// was written to the state directory.
	if entries, _ := filepath.Glob(filepath.Join(d.Conversations(), "*")); len(entries) != 0 {
		t.Fatalf("the state directory holds %q", entries)
	}
}

func TestAiResumeReportsABusyConversationAfterTwoSeconds(t *testing.T) {
	d := aiState(t)
	aiTerminalPTY(t)
	id := store.NewID()
	lock, err := d.Lock(id)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()

	start := time.Now()
	r := runCommand("ai", "resume", id)
	took := time.Since(start)
	if r.code != 1 || strings.TrimSpace(r.stderr) != ui.AI("busy", id) {
		t.Fatalf("ai resume of a busy conversation = %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
	}
	if took < store.ResumeWait || took > store.ResumeWait+5*time.Second {
		t.Fatalf("ai resume said busy after %v, want after %v", took, store.ResumeWait)
	}
}

func TestAiRefusesAnUnknownHarnessAndANonTerminal(t *testing.T) {
	aiState(t)
	if r := runCommand("ai", "--harness", "gemini"); r.code != 1 || strings.TrimSpace(r.stderr) != ui.AI("no-harness", "gemini") {
		t.Errorf("ai --harness gemini = %d, stderr %q", r.code, r.stderr)
	}
	// TestMain makes the terminal /dev/null.
	if r := runCommand("ai", "hello"); r.code != 1 || strings.TrimSpace(r.stderr) != ui.Message("notty", "ai") {
		t.Errorf("ai without a terminal = %d, stderr %q", r.code, r.stderr)
	}
	if r := runCommand("ai", "resume", store.NewID()); r.code != 1 || strings.TrimSpace(r.stderr) != ui.Message("notty", "ai") {
		t.Errorf("ai resume without a terminal = %d, stderr %q", r.code, r.stderr)
	}
}
