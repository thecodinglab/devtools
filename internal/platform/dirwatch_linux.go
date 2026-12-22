package platform

import (
	"encoding/binary"
	"errors"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// dirEvents are the changes of a directory's entries, and of the directory
// itself. Writes are left out: a log that grows in a watched directory
// wakes nobody.
const dirEvents = unix.IN_CREATE | unix.IN_DELETE | unix.IN_MOVED_FROM | unix.IN_MOVED_TO |
	unix.IN_DELETE_SELF | unix.IN_MOVE_SELF | unix.IN_ONLYDIR

// dirGone are the events after which the watch no longer tells everything: a
// directory went, or the kernel dropped events.
const dirGone = unix.IN_DELETE_SELF | unix.IN_MOVE_SELF | unix.IN_IGNORED | unix.IN_UNMOUNT | unix.IN_Q_OVERFLOW

// watchDirs calls fn after each batch of changes, until stop is called, or
// gone once the watch is to be replaced, and then nothing any more.
func watchDirs(dirs []string, fn, gone func()) (stop func(), err error) {
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return nil, os.NewSyscallError("inotify_init1", err)
	}
	f := os.NewFile(uintptr(fd), "inotify")
	for _, dir := range dirs {
		if _, err := unix.InotifyAddWatch(fd, dir, dirEvents); err != nil {
			f.Close()
			return nil, &os.PathError{Op: "inotify_add_watch", Path: dir, Err: err}
		}
	}
	if err := f.SetReadDeadline(time.Time{}); err != nil {
		f.Close()
		return nil, err // the runtime does not poll it
	}
	go func() {
		// Which entry changed is not looked at: the reader of the watch
		// looks at the directory.
		buf := make([]byte, 4096)
		for {
			n, err := f.Read(buf)
			if errors.Is(err, unix.EINTR) {
				continue
			}
			if err != nil {
				return // closed
			}
			if eventMask(buf[:n])&dirGone != 0 {
				gone()
				return
			}
			fn()
		}
	}()
	return func() { f.Close() }, nil
}

// eventMask is the masks of the inotify events in b, joined.
func eventMask(b []byte) (mask uint32) {
	for len(b) >= unix.SizeofInotifyEvent { // wd, mask, cookie, length of the name
		mask |= binary.NativeEndian.Uint32(b[4:])
		size := unix.SizeofInotifyEvent + int(binary.NativeEndian.Uint32(b[12:]))
		b = b[min(size, len(b)):]
	}
	return mask
}
