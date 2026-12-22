package platform

import (
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// watchExit waits for a pidfd to turn readable, which it does once the
// process has ended. The runtime's own epoll waits for it, so a watch is a
// parked goroutine and a descriptor, and no thread.
func watchExit(pid int, fn func()) (func(), error) {
	if pid <= 0 {
		return nil, os.NewSyscallError("pidfd_open", unix.EINVAL)
	}
	fd, err := unix.PidfdOpen(pid, unix.PIDFD_NONBLOCK)
	if err == unix.EINVAL { // the flag is of Linux 5.10
		if fd, err = unix.PidfdOpen(pid, 0); err == nil {
			if err = unix.SetNonblock(fd, true); err != nil {
				unix.Close(fd)
			}
		}
	}
	if err == unix.ESRCH {
		go fn()
		return func() {}, nil
	}
	if err != nil {
		return nil, os.NewSyscallError("pidfd_open", err)
	}
	f := os.NewFile(uintptr(fd), "pidfd")
	rc, err := f.SyscallConn()
	if err == nil {
		err = f.SetReadDeadline(time.Time{}) // fails when the runtime does not poll it
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	go func() {
		defer f.Close()
		if rc.Read(func(fd uintptr) bool { return readable(int(fd)) }) == nil {
			fn()
		}
	}()
	return func() { f.Close() }, nil
}

// readable reports whether fd is readable now.
func readable(fd int) bool {
	p := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	for {
		n, err := unix.Poll(p, 0)
		if err == unix.EINTR {
			continue
		}
		return err != nil || n > 0
	}
}
