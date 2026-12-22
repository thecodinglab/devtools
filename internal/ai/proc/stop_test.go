package proc

import (
	"bufio"
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"devtools/internal/ai/harness"
	"devtools/internal/platform"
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
	// Pane.Close kills the host. The limit adds stopSlack for a loaded
	// machine, so passing it does not show that the stop beats that SIGKILL.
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

func TestNothingTheHarnessLeftInItsGroupOutlivesItOrHoldsItsPipes(t *testing.T) {
	// The harness exits on EOF; the process it started in its group (an
	// MCP server) ignores SIGTERM and keeps its stdout and stderr.
	p := startHelper(t, helperParent)
	out := bufio.NewReader(p)
	child := 0
	for ready := false; !ready || child == 0; {
		line := make(chan string, 1)
		go func() {
			s, _ := out.ReadString('\n')
			line <- strings.TrimSpace(s)
		}()
		select {
		case s := <-line:
			switch {
			case s == "ready":
				ready = true
			case strings.HasPrefix(s, "child "):
				child, _ = strconv.Atoi(strings.TrimPrefix(s, "child "))
			default:
				t.Fatalf("the helper printed %q", s)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the helper and its child did not start within 10s")
		}
	}
	t.Cleanup(func() {
		if alive(child) {
			syscall.Kill(child, syscall.SIGKILL)
		}
	})

	if err := Stop(p, DefaultBudget); err != nil {
		t.Fatalf("Stop: %v, want the exit code 0 of a harness that ended on EOF", err)
	}
	// Stop has reaped the harness; the child went with it, so stdout and
	// stderr end, and a driver draining them is not left waiting.
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		io.Copy(io.Discard, out)
		io.Copy(io.Discard, p.Stderr())
	}()
	select {
	case <-drained:
	case <-time.After(5 * time.Second):
		t.Fatal("stdout or stderr still open 5s after Stop: the harness's child holds them")
	}
	if start, _ := platform.StartTime(child); !waitGone(child, start, 2*time.Second) {
		t.Fatalf("the child %d of the harness outlived it", child)
	}
}

func TestNoSignalGoesOutBetweenTheExitOfTheHarnessAndItsReap(t *testing.T) {
	entered, release := make(chan error, 1), make(chan struct{})
	reapHook = func(pid int) {
		// The harness has exited and is not reaped: its pid, and with it
		// the group's id, are still taken.
		_, err := platform.StartTime(pid)
		entered <- err
		<-release
	}
	t.Cleanup(func() { reapHook = nil })
	argv, env := testkit.HelperCommand("exit", "0")
	p, err := Start(context.Background(), argv, cleanEnv(t, env...), "")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	select {
	case err := <-entered:
		if err != nil {
			t.Fatalf("between the exit and the reap the harness's pid is free: %v", err)
		}
	case <-time.After(10 * time.Second):
		close(release)
		t.Fatal("the reaper did not see the exit within 10s")
	}
	// A signal now waits for the reap, and then is not sent at all.
	signalled := make(chan error, 1)
	go func() { signalled <- p.Signal(syscall.SIGTERM) }()
	select {
	case err := <-signalled:
		close(release)
		t.Fatalf("Signal returned (%v) while the harness was being reaped", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-signalled; err != nil {
		t.Fatalf("Signal after the reap: %v", err)
	}
	if err := p.Wait(); err != nil {
		t.Fatal(err)
	}
}
