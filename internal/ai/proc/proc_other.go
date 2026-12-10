//go:build !linux

package proc

import "syscall"

// sysProcAttr starts the harness in a session of its own, so that it leads
// a process group of its own and no terminal's hangup reaches it. macOS has
// no equivalent of Linux's Pdeathsig: a harness that ignores EOF outlives a
// host killed outright, until a later host ends it (EndLeftover).
func sysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true}
}
