package proc

import (
	"errors"
	"syscall"
)

// waitExited blocks until pid, a child of this process, has exited, and
// reports whether it could tell; it does not reap it, so the pid and the
// group id stay taken until the caller does. It watches for NOTE_EXIT with
// kqueue: macOS has no waitid with WNOWAIT that Go trusts (os uses none on
// darwin). A child that has exited already, a zombie, makes the
// registration fail with ESRCH, which also means it has exited.
func waitExited(pid int) bool {
	kq, err := syscall.Kqueue()
	if err != nil {
		return false
	}
	defer syscall.Close(kq)
	var ev syscall.Kevent_t
	syscall.SetKevent(&ev, pid, syscall.EVFILT_PROC, syscall.EV_ADD|syscall.EV_ONESHOT)
	ev.Fflags = syscall.NOTE_EXIT
	for {
		_, err := syscall.Kevent(kq, []syscall.Kevent_t{ev}, nil, nil)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if errors.Is(err, syscall.ESRCH) {
			return true
		}
		if err != nil {
			return false
		}
		break
	}
	events := make([]syscall.Kevent_t, 1)
	for {
		n, err := syscall.Kevent(kq, nil, events, nil)
		if errors.Is(err, syscall.EINTR) || err == nil && n == 0 {
			continue
		}
		if err != nil {
			return false
		}
		if events[0].Flags&syscall.EV_ERROR != 0 {
			return syscall.Errno(events[0].Data) == syscall.ESRCH
		}
		return events[0].Fflags&syscall.NOTE_EXIT != 0
	}
}
