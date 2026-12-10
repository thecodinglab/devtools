package proc

import (
	"errors"
	"fmt"
	"syscall"
	"time"
)

// Budget bounds the two waits of the stop sequence: EOF is how long the
// harness has to exit after its stdin is closed, Term how long it has after
// SIGTERM to its group.
type Budget struct {
	EOF, Term time.Duration
}

// DefaultBudget is the budget of the host. When the host leads a pane,
// Pane.Close sends it SIGTERM after 250 ms and SIGKILL after 500 ms
// (internal/pane, KillGrace); two waits of 200 ms end the harness before
// that SIGKILL, two of 300 ms were cut by it in P0 and orphaned a harness
// that ignored EOF and SIGTERM. Both harnesses exit on EOF within 45 ms
// (P0), so the first wait is rarely spent.
var DefaultBudget = Budget{EOF: 200 * time.Millisecond, Term: 200 * time.Millisecond}

// reapBound is how long Stop waits for the reap after SIGKILL. SIGKILL
// cannot be caught or ignored, so only a process stuck in the kernel (an
// uninterruptible wait on a dead file system) takes longer; Stop then
// returns ErrNotReaped instead of hanging the host, and the reaper goroutine
// still reaps the process if it ever ends.
const reapBound = time.Second

// ErrNotReaped is what Stop returns when the harness survived SIGKILL for
// longer than reapBound.
var ErrNotReaped = errors.New("proc: the harness was not reaped after SIGKILL")

// Stop ends the harness and reaps it, within b.EOF + b.Term plus the reap
// after SIGKILL (section 2 of the plan, the stop sequence):
//
//  1. It closes the harness's stdin and waits at most b.EOF for the exit.
//  2. It sends SIGTERM to the harness's group and waits at most b.Term.
//  3. It sends SIGKILL to the group and waits for the reap, at most
//     reapBound.
//
// Each step is skipped once the harness is reaped. ESRCH and EPERM from
// kill mean "gone or going" and the reap decides. However the harness
// ends, the processes it left in its group are sent SIGKILL before it is
// reaped (see reap), so none of them outlives Stop holding its stdout or
// stderr open. Stop returns what Wait
// returns: nil for exit code 0, a *harness.ExitError otherwise, so the
// caller can tell a harness that ended on EOF from one that had to be
// killed.
//
// The sequence runs once per process. A second call while it runs, from
// any goroutine (the host's handler of a SIGTERM that arrives while it is
// stopping: "keep stopping, do not start over"), joins it: it waits for
// the running sequence, ignores its own budget, and returns the same
// result. A call after the sequence has ended returns that result at once.
func Stop(p *Process, b Budget) error {
	p.stopOnce.Do(func() { p.stopErr = p.stop(b) })
	return p.stopErr
}

func (p *Process) stop(b Budget) error {
	p.CloseWrite()
	if p.waitReaped(b.EOF) {
		return p.Wait()
	}
	if err := p.Signal(syscall.SIGTERM); err != nil {
		return err
	}
	if p.waitReaped(b.Term) {
		return p.Wait()
	}
	if err := p.Signal(syscall.SIGKILL); err != nil {
		return err
	}
	if !p.waitReaped(reapBound) {
		return fmt.Errorf("%w (pid %d, %v)", ErrNotReaped, p.pid, reapBound)
	}
	return p.Wait()
}

// waitReaped waits at most d for the reap and reports whether it happened.
func (p *Process) waitReaped(d time.Duration) bool {
	select {
	case <-p.reaped:
		return true
	default:
	}
	if d <= 0 {
		return false
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-p.reaped:
		return true
	case <-t.C:
		return false
	}
}
