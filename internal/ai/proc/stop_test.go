package proc

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"devtools/internal/ai/harness"
	"devtools/internal/testkit"
)

// stopSlack is what the timing assertions allow on top of the budget: the
// signal, the kernel's delivery and the reap, on a loaded machine.
const stopSlack = 150 * time.Millisecond

func TestTheStopSequenceEndsAHarnessThatIgnoresEOFAndSIGTERMWithinItsBudget(t *testing.T) {
	p := startHelper(t, helperStubborn)
	if got := firstLine(t, p); got != "ready" {
		t.Fatalf("the helper printed %q", got)
	}
	start := time.Now()
	err := Stop(p, DefaultBudget)
	took := time.Since(start)
	var ee *harness.ExitError
	if !errors.As(err, &ee) || ee.Signal != "killed" {
		t.Fatalf("Stop: %v, want the harness killed", err)
	}
	budget := DefaultBudget.EOF + DefaultBudget.Term
	if took < budget {
		t.Fatalf("Stop took %v, less than its two waits of %v: a step was skipped", took, budget)
	}
	// The plan's bound: about 450 ms, inside the 500 ms after which
	// Pane.Close kills the host.
	if took > budget+50*time.Millisecond+stopSlack {
		t.Fatalf("Stop took %v, want about %v", took, budget+50*time.Millisecond)
	}
	if !errors.Is(p.Wait(), err) {
		t.Fatalf("Wait after Stop: %v, Stop said %v", p.Wait(), err)
	}
}

func TestAHarnessThatExitsOnEOFIsReapedWithoutASignal(t *testing.T) {
	argv, env := testkit.HelperCommand("cat")
	p, err := Start(context.Background(), argv, cleanEnv(t, env...), "")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	// The helper copies its stdin; a line back means it runs.
	if _, err := io.WriteString(p, "ready\n"); err != nil {
		t.Fatal(err)
	}
	if got := firstLine(t, p); got != "ready" {
		t.Fatalf("the helper printed %q", got)
	}
	start := time.Now()
	if err := Stop(p, DefaultBudget); err != nil {
		t.Fatalf("Stop: %v, want the exit code 0 of a harness that ended on EOF", err)
	}
	if took := time.Since(start); took >= DefaultBudget.EOF {
		t.Fatalf("Stop took %v, so it waited out the EOF step", took)
	}
}

func TestASecondStopJoinsTheFirstInsteadOfStartingOver(t *testing.T) {
	p := startHelper(t, helperStubborn)
	firstLine(t, p)
	start := time.Now()
	first := make(chan error, 1)
	go func() { first <- Stop(p, DefaultBudget) }()

	// The second call comes during the SIGTERM wait, as a SIGTERM to a
	// stopping host does; a fresh sequence would take its own 400 ms.
	time.Sleep(DefaultBudget.EOF + DefaultBudget.Term/2)
	second := time.Now()
	err2 := Stop(p, Budget{EOF: time.Hour, Term: time.Hour})
	if took := time.Since(second); took > DefaultBudget.Term/2+50*time.Millisecond+stopSlack {
		t.Fatalf("the second Stop took %v: it did not join the running one", took)
	}
	err1 := <-first
	if took := time.Since(start); took > DefaultBudget.EOF+DefaultBudget.Term+50*time.Millisecond+stopSlack {
		t.Fatalf("both stops took %v", took)
	}
	var ee *harness.ExitError
	if !errors.As(err1, &ee) || ee.Signal != "killed" || err2 != err1 {
		t.Fatalf("the stops returned %v and %v, want the same kill", err1, err2)
	}
	// A third call after the end returns the result at once.
	third := time.Now()
	if err3 := Stop(p, DefaultBudget); err3 != err1 || time.Since(third) > 100*time.Millisecond {
		t.Fatalf("a Stop after the end: %v after %v", err3, time.Since(third))
	}
}
