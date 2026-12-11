package devgit

import "golang.org/x/sys/unix"

// waitExited blocks until the child pid has ended, without reaping it, and
// reports whether it could tell. macOS has no waitid in golang.org/x/sys,
// so the end is awaited with a kqueue filter on the process (NOTE_EXIT); a
// child that already ended cannot be registered (ESRCH), which also means it
// has ended. While the child is not reaped its pid, and with it its process
// group id, cannot be given to another process, so a signal to the group
// sent before the reaping cannot hit a stranger. The same wait serves
// internal/pane; devgit keeps its own copy rather than import the pane.
//
// false means the kqueue could not be used (no descriptor left, say) and
// nothing is known of the child; the caller then waits as exec does.
func waitExited(pid int) bool {
	kq, err := unix.Kqueue()
	if err != nil {
		return false
	}
	defer unix.Close(kq)
	var ev unix.Kevent_t
	unix.SetKevent(&ev, pid, unix.EVFILT_PROC, unix.EV_ADD|unix.EV_ONESHOT)
	ev.Fflags = unix.NOTE_EXIT
	out := make([]unix.Kevent_t, 1)
	for {
		n, err := unix.Kevent(kq, []unix.Kevent_t{ev}, out, nil)
		if err == unix.EINTR {
			continue
		}
		if err == unix.ESRCH {
			return true
		}
		if err != nil {
			return false
		}
		if n == 0 {
			continue
		}
		// an EV_ERROR entry carries the error of the registration in Data:
		// ESRCH is a child that has ended, anything else is not knowing
		if out[0].Flags&unix.EV_ERROR != 0 {
			return unix.Errno(out[0].Data) == unix.ESRCH
		}
		return true
	}
}
