package host

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/proc"
)

// stubborn starts a host inside a pane whose harness is the fake claude
// at its worst: it ignores the end of its stdin and SIGTERM, so only the
// SIGKILL at the end of the stop sequence ends it. It returns the host
// and the channel its signals come from.
func stubborn(t *testing.T, budget proc.Budget) (*Host, chan os.Signal) {
	t.Helper()
	o, _, _ := fakeHarness(t, harness.Claude, filepath.Join("..", "harness", "claude", "testdata", "text-turn.ndjson"),
		aitest.ModeIgnoreEOF+","+aitest.ModeIgnoreTerm)
	sigs := make(chan os.Signal, 4)
	o.Signals = sigs
	o.InPane = true
	o.Budget = budget
	h := start(t, o)
	if h.HarnessPid() == 0 || h.Socket() == "" {
		t.Fatalf("the host runs harness %d at %q", h.HarnessPid(), h.Socket())
	}
	return h, sigs
}

// alive reports whether pid exists.
func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

func TestSighupInsideAPaneStopsTheHarnessWithinItsBudgetAndRemovesTheSocket(t *testing.T) {
	budget := proc.DefaultBudget
	h, sigs := stubborn(t, budget)
	pid := h.HarnessPid()
	begin := time.Now()
	sigs <- syscall.SIGHUP

	// The socket goes first, while the harness still runs.
	waitFor(t, "the removal of the socket", func() bool {
		_, err := os.Lstat(h.Socket())
		return errors.Is(err, os.ErrNotExist)
	})
	if !alive(pid) {
		t.Fatal("the harness was gone before the socket")
	}
	if time.Since(begin) > budget.EOF {
		t.Fatalf("the socket was removed only after %v", time.Since(begin))
	}

	select {
	case <-h.Done():
	case <-time.After(budget.EOF + budget.Term + 2*time.Second):
		t.Fatal("the host did not stop")
	}
	el := time.Since(begin)
	if el < budget.EOF+budget.Term-20*time.Millisecond || el > budget.EOF+budget.Term+time.Second {
		t.Fatalf("the stop took %v, want about the budget of %v", el, budget.EOF+budget.Term)
	}
	var ee *harness.ExitError
	if err := h.Exit(); !errors.As(err, &ee) || ee.Signal != "killed" {
		t.Fatalf("the stubborn harness ended with %v, want SIGKILL", err)
	}
	if alive(pid) {
		t.Fatal("the harness outlived the host")
	}
}

func TestASigtermDuringTheStopKeepsStopping(t *testing.T) {
	budget := proc.Budget{EOF: 150 * time.Millisecond, Term: 150 * time.Millisecond}
	h, sigs := stubborn(t, budget)
	pid := h.HarnessPid()
	begin := time.Now()
	sigs <- syscall.SIGHUP
	// Pane.Close escalates while the host is in the middle of its stop:
	// SIGTERM during the wait for EOF, and again during the wait after
	// the group's SIGTERM.
	time.Sleep(50 * time.Millisecond)
	sigs <- syscall.SIGTERM
	time.Sleep(150 * time.Millisecond)
	sigs <- syscall.SIGTERM
	select {
	case <-h.Done():
		t.Fatalf("the host gave up its stop after %v", time.Since(begin))
	case <-time.After(10 * time.Millisecond):
	}

	select {
	case <-h.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the host did not stop")
	}
	el := time.Since(begin)
	// Started over at a SIGTERM, the stop would end a full budget after
	// the last one, at 500 ms or later.
	if el < budget.EOF+budget.Term-20*time.Millisecond || el >= 200*time.Millisecond+budget.EOF+budget.Term {
		t.Fatalf("the stop took %v, want one budget of %v", el, budget.EOF+budget.Term)
	}
	var ee *harness.ExitError
	if err := h.Exit(); !errors.As(err, &ee) || ee.Signal != "killed" || alive(pid) {
		t.Fatalf("the harness ended with %v, alive %v", err, alive(pid))
	}
}

func TestAHangupOutsideAPaneStopsTheHostUntilP3(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	sigs := make(chan os.Signal, 1)
	o.Signals = sigs
	h := start(t, o)
	sigs <- syscall.SIGHUP
	select {
	case <-h.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the host did not stop on a hangup outside a pane")
	}
	if calls := f.claude.Started()[0].Calls(); len(calls) != 1 || calls[0].Method != harness.CallClose {
		t.Fatalf("the session was called %+v", calls)
	}
	if _, err := h.Conversation().Send(context.Background(), harness.Input{Text: "x"}); err == nil {
		t.Fatal("a stopped host took a message")
	}
}
