package platform

import "golang.org/x/sys/unix"

// physicalMemory reads hw.memsize, the installed memory in bytes as a
// 64-bit integer.
func physicalMemory() (uint64, error) { return unix.SysctlUint64("hw.memsize") }
