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
// pid, start time and argv, and the next host of the same conversation ends
// a harness that is still there (section 2 of the plan). A pid alone is not
// enough: by then the system may have handed it to another process. Nor is
// a pid with its argv: every Codex runs "codex app-server", so a pid handed
// to another conversation's Codex has the recorded argv too. So a leftover
// is a process with the recorded pid, the recorded start time
// (platform.StartTime) and the recorded command line, checked again right
// before every signal, and nothing else is ever signalled.

// FindLeftover looks pid up in the process table (platform.Procs) and
// reports whether it is the process a host started a harness as: started
// at start (platform.StartTime) and running argv (see matchArgv for what
// counts as the same command line). A start time of 0, which a host
// records when it could not read one, names no process: without it a pid
// reused by a process with the same command line would pass.
func FindLeftover(pid int, start int64, argv []string) (platform.Proc, bool, error) {
	if pid <= 1 || start == 0 || len(argv) == 0 {
		return platform.Proc{}, false, nil
	}
	if now, err := platform.StartTime(pid); err != nil || now != start {
		return platform.Proc{}, false, nil // gone, or another process now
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

// EndLeftover ends the process pid when it is the harness started at
// start with argv (FindLeftover) and reports whether it did; any other
// process is left alone. The leftover's stdin is closed already, since its
// host is gone, so the sequence starts at SIGTERM: to its process group
// when it leads one (a harness does, from its setsid), to it alone
// otherwise; then at most b.Term for it to go, then SIGKILL, and at most
// reapBound for it to go. The process is looked up again right before
// each signal, since the pid may have been handed out anew in between.
// ESRCH and EPERM from kill mean gone or going.
func EndLeftover(pid int, start int64, argv []string, b Budget) (bool, error) {
	signal := func(sig syscall.Signal) (bool, error) {
		pr, ok, err := FindLeftover(pid, start, argv)
		if err != nil || !ok {
			return false, err
		}
		if pr.Pgid == pid {
			return true, signalGroup(pid, sig)
		}
		if err := syscall.Kill(pid, sig); err != nil && !goneOrGoing(err) {
			return true, fmt.Errorf("proc: %v to %d: %w", sig, pid, err)
		}
		return true, nil
	}
	if ok, err := signal(syscall.SIGTERM); err != nil || !ok {
		return ok, err
	}
	if waitGone(pid, start, b.Term) {
		return true, nil
	}
	if ok, err := signal(syscall.SIGKILL); err != nil || !ok {
		// Not the leftover any more: it went during the wait, and the pid
		// belongs to another process now.
		return true, err
	}
	if !waitGone(pid, start, reapBound) {
		return true, fmt.Errorf("%w (leftover pid %d, %v)", ErrNotReaped, pid, reapBound)
	}
	return true, nil
}

// waitGone waits at most d for the process pid that started at start to end,
// which the kernel says (platform.WatchExit), and reports whether it did. On a
// system that cannot watch it, or when that was the end of another process,
// it waits all of d and looks then.
func waitGone(pid int, start int64, d time.Duration) bool {
	if !alive(pid) {
		return true
	}
	ended := make(chan struct{})
	if stop, err := platform.WatchExit(pid, func() { close(ended) }); err == nil {
		defer stop()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ended:
		if runs, err := platform.Running(pid, start); err != nil || !runs {
			return true
		}
		<-t.C
	case <-t.C:
	}
	return !alive(pid)
}

// alive reports whether a process pid exists that this user may signal.
// EPERM means the pid now belongs to another user, so the leftover is gone.
func alive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || !errors.Is(err, syscall.ESRCH) && !errors.Is(err, syscall.EPERM)
}
