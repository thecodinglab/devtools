package proc

import (
	"errors"

	"golang.org/x/sys/unix"
)

// waitExited blocks until pid, a child of this process, has exited, and
// reports whether it could tell; it does not reap it (WNOWAIT), so the pid
// and the group id stay taken until the caller does.
func waitExited(pid int) bool {
	for {
		var info unix.Siginfo
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return err == nil
	}
}
