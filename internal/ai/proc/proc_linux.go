package proc

import "syscall"

// sysProcAttr starts the harness in a session of its own, so that it leads
// a process group of its own and no terminal's hangup reaches it, and asks
// the kernel to SIGKILL it when the host dies (Pdeathsig), the backstop for
// a host killed outright whose harness ignores EOF.
//
// Pdeathsig fires when the thread that forked the harness exits, not the
// host process. The Go runtime does not end its threads, except one a
// goroutine locked with runtime.LockOSThread and left locked when it
// returned; the host never starts a harness from such a goroutine.
func sysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true, Pdeathsig: syscall.SIGKILL}
}
