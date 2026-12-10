package proc

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"devtools/internal/platform"
)

// A host killed outright leaves its harness behind when the harness
// ignores EOF; macOS has no Pdeathsig. The run file records the harness's
// pid and argv, and the next host of the same conversation ends a harness
// that is still there (section 2 of the plan). A pid alone is not enough:
// by then the system may have handed it to another process. So a leftover
// is a process with the recorded pid whose command line is the recorded
// one, and nothing else is ever signalled.

// pollEvery is how often EndLeftover looks whether the leftover is gone.
const pollEvery = 10 * time.Millisecond

// FindLeftover looks pid up in the process table (platform.Procs) and
// reports whether it runs argv, the command line a host started a harness
// with. See matchArgv for what counts as the same command line.
func FindLeftover(pid int, argv []string) (platform.Proc, bool, error) {
	if pid <= 1 || len(argv) == 0 {
		return platform.Proc{}, false, nil
	}
	procs, err := platform.Procs()
	if err != nil {
		return platform.Proc{}, false, fmt.Errorf("proc: listing the processes: %w", err)
	}
	for _, pr := range procs {
		if pr.Pid == pid {
			return pr, matchArgv(pr.Args, argv), nil
		}
	}
	return platform.Proc{}, false, nil
}

// matchArgv reports whether args, a process's command line as the process
// table shows it, is the command line argv a host started. The arguments
// after the program must be equal, and the program by its base name, since
// the host starts "claude" found on PATH and the table may show it by its
// path. Words before them are allowed: a harness that is a script shows
// its interpreter first ("node /path/to/claude -p ...").
func matchArgv(args, argv []string) bool {
	if len(argv) == 0 || len(args) < len(argv) {
		return false
	}
	off := len(args) - len(argv)
	return filepath.Base(args[off]) == filepath.Base(argv[0]) && slices.Equal(args[off+1:], argv[1:])
}

// EndLeftover ends the process pid when it runs argv (FindLeftover) and
// reports whether it did; a process with another command line is left
// alone. The leftover's stdin is closed already, since its host is gone,
// so the sequence starts at SIGTERM: to its process group when it leads
// one (a harness does, from its setsid), to it alone otherwise; then at
// most b.Term for it to go, then SIGKILL after its command line is checked
// once more, and at most reapBound for it to go. ESRCH and EPERM from kill
// mean gone or going.
func EndLeftover(pid int, argv []string, b Budget) (bool, error) {
	pr, ok, err := FindLeftover(pid, argv)
	if err != nil || !ok {
		return false, err
	}
	signal := func(sig syscall.Signal) error {
		if pr.Pgid == pid {
			return signalGroup(pid, sig)
		}
		if err := syscall.Kill(pid, sig); err != nil && !goneOrGoing(err) {
			return fmt.Errorf("proc: %v to %d: %w", sig, pid, err)
		}
		return nil
	}
	if err := signal(syscall.SIGTERM); err != nil {
		return true, err
	}
	if waitGone(pid, b.Term) {
		return true, nil
	}
	// The wait was long enough for the pid to be reused; look again.
	if _, ok, err := FindLeftover(pid, argv); err != nil || !ok {
		return true, err
	}
	if err := signal(syscall.SIGKILL); err != nil {
		return true, err
	}
	if !waitGone(pid, reapBound) {
		return true, fmt.Errorf("%w (leftover pid %d, %v)", ErrNotReaped, pid, reapBound)
	}
	return true, nil
}

// waitGone polls at most d for pid to be gone and reports whether it is.
// A leftover's parent is gone, so init reaps it as soon as it exits.
func waitGone(pid int, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		if !alive(pid) {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(min(pollEvery, time.Until(deadline)))
	}
}

// alive reports whether a process pid exists that this user may signal.
// EPERM means the pid now belongs to another user, so the leftover is gone.
func alive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || !errors.Is(err, syscall.ESRCH) && !errors.Is(err, syscall.EPERM)
}
