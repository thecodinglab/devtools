//go:build unix

package host

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// moveStdio is the real Options.MoveStdio: it opens /dev/null and puts it
// on descriptor 0, and log on 1 and 2 (/dev/null on all three when log is
// nil), with dup2. unix.Dup2 is dup3 with no flags on linux/arm64, which
// has no dup2 of its own. The descriptors made by dup2 do not have
// close-on-exec set, as standard descriptors must not. Every descriptor
// is tried; the errors are joined.
//
// Neither source may itself be one of 0, 1 and 2, or the move would
// overwrite or close it: a process started with one of them closed gets
// it back from the next open. openLog lifts the log above 2 (liftFile),
// and /dev/null is lifted here.
func moveStdio(log *os.File) error {
	null, err := unix.Open(os.DevNull, unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("%s: %w", os.DevNull, err)
	}
	if null, err = liftFd(null); err != nil {
		return fmt.Errorf("%s: %w", os.DevNull, err)
	}
	defer unix.Close(null)
	out := null
	if log != nil {
		out = int(log.Fd())
	}
	var errs []error
	for fd, from := range []int{null, out, out} {
		if err := unix.Dup2(from, fd); err != nil {
			errs = append(errs, fmt.Errorf("descriptor %d: %w", fd, err))
		}
	}
	return errors.Join(errs...)
}

// liftFd returns fd when it is above 2, and otherwise a close-on-exec
// duplicate of it above 2, closing fd: a standard descriptor that was
// closed is about to be filled by moveStdio.
func liftFd(fd int) (int, error) {
	if fd > 2 {
		return fd, nil
	}
	hi, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 3)
	unix.Close(fd)
	if err != nil {
		return -1, err
	}
	return hi, nil
}

// liftFile is liftFd for an open file: f itself when its descriptor is
// above 2, and otherwise a file of a duplicate above 2, f closed.
func liftFile(f *os.File) (*os.File, error) {
	fd := int(f.Fd())
	if fd > 2 {
		return f, nil
	}
	hi, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 3)
	name := f.Name()
	f.Close()
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(hi), name), nil
}

// openLog opens the log of h's conversation for appending, making the log
// directory 0700 first. The log is a file of the state directory that
// anything may have put there, so it is opened as one that may be
// foreign: non-blocking, so that a fifo without a reader fails the open
// (ENXIO) instead of blocking it, and with it the start of a headless
// host before its lock or the detach of a host whose terminal is gone;
// without following a symlink (ELOOP); and what was opened is checked
// through the descriptor: a regular file of this user, anything else
// closed and refused. The caller then puts /dev/null where the log would
// have gone. A log that exists with a wider mode is narrowed to 0600: it
// holds the host's lines and whatever the process printed. The descriptor
// is put back in blocking mode before it is used, since it becomes the
// process's standard output and error.
func openLog(h *Host) (*os.File, error) {
	if err := h.dir.MakeLogs(); err != nil {
		return nil, err
	}
	path := h.dir.LogPath(h.id)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*os.File, error) {
		f.Close()
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		return fail(err)
	}
	if !fi.Mode().IsRegular() {
		return fail(fmt.Errorf("%s is not a regular file", path))
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Getuid() {
		return fail(fmt.Errorf("%s belongs to another user", path))
	}
	if err := f.Chmod(0o600); err != nil {
		return fail(err)
	}
	if err := unix.SetNonblock(int(f.Fd()), false); err != nil {
		return fail(err)
	}
	return liftFile(f)
}
