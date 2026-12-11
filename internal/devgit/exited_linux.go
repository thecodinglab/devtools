package devgit

import "golang.org/x/sys/unix"

// waitExited blocks until the child pid has ended, without reaping it
// (waitid with WNOWAIT), and reports whether it could tell. While the
// child is not reaped its pid, and with it its process group id, cannot be
// given to another process, so a signal to the group sent before the
// reaping cannot hit a stranger. The same wait serves internal/pane; devgit
// keeps its own copy rather than import the pane.
//
// false means waitid failed for another reason than a signal and nothing
// is known of the child; the caller then waits as exec does.
func waitExited(pid int) bool {
	var info unix.Siginfo
	for {
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if err != unix.EINTR {
			return err == nil
		}
	}
}
