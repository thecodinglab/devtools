package cli

import "golang.org/x/sys/unix"

// The requests that read and write the attributes of a terminal; the last
// one also discards the input the terminal holds that nobody read yet.
const (
	ioctlGetTermios      = unix.TCGETS
	ioctlSetTermios      = unix.TCSETS
	ioctlSetTermiosFlush = unix.TCSETSF
)
