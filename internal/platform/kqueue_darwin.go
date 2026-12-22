package platform

import (
	"errors"
	"os"
	"sync"

	"golang.org/x/sys/unix"
)

// The kernel's notifications on macOS: one kqueue of the process and one
// goroutine that waits on it, for every watch of WatchExit and WatchDirs.
//
// provisional E2: written from the kqueue documentation and type-checked
// only; not run on a Mac yet.

type kernelQueue struct {
	fd    int
	mu    sync.Mutex
	exits map[int]map[*exitWatch]struct{} // by pid
	dirs  map[int]dirFuncs                // by the directory's descriptor
}

// dirFuncs are what a directory's watch calls: gone when the directory
// itself went, fn for any other change.
type dirFuncs struct{ fn, gone func() }

type exitWatch struct{ fn func() }

// events is the queue of the process, made at the first watch.
var events = sync.OnceValues(func() (*kernelQueue, error) {
	fd, err := unix.Kqueue()
	if err != nil {
		return nil, os.NewSyscallError("kqueue", err)
	}
	unix.CloseOnExec(fd) // a fork does not inherit it; the exec of a live upgrade would
	q := &kernelQueue{fd: fd, exits: map[int]map[*exitWatch]struct{}{}, dirs: map[int]dirFuncs{}}
	go q.run()
	return q, nil
})

// change registers or removes one filter.
func (q *kernelQueue) change(ident, filter, flags int, fflags uint32) error {
	var ev unix.Kevent_t
	unix.SetKevent(&ev, ident, filter, flags)
	ev.Fflags = fflags
	for {
		_, err := unix.Kevent(q.fd, []unix.Kevent_t{ev}, nil, nil)
		if err != unix.EINTR {
			return err
		}
	}
}

// run calls the functions of the watches as their events come.
func (q *kernelQueue) run() {
	evs := make([]unix.Kevent_t, 64)
	for {
		n, err := unix.Kevent(q.fd, nil, evs, nil)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return // the queue is never closed: this does not happen
		}
		for i := range evs[:n] {
			id := int(evs[i].Ident)
			switch int(evs[i].Filter) {
			case unix.EVFILT_PROC:
				q.mu.Lock()
				ended := q.exits[id]
				delete(q.exits, id)
				q.mu.Unlock()
				for w := range ended {
					go w.fn()
				}
			case unix.EVFILT_VNODE:
				q.mu.Lock()
				d, ok := q.dirs[id]
				q.mu.Unlock()
				switch {
				case !ok:
				case evs[i].Fflags&dirGone != 0:
					go d.gone() // it opens the directories anew, which may block
				default:
					d.fn()
				}
			}
		}
	}
}

func watchExit(pid int, fn func()) (func(), error) {
	if pid <= 0 {
		return nil, os.NewSyscallError("kevent", unix.EINVAL)
	}
	q, err := events()
	if err != nil {
		return nil, err
	}
	w := &exitWatch{fn: fn}
	// The lock is held across the registration, so an event that comes at
	// once finds the watch in the map.
	q.mu.Lock()
	defer q.mu.Unlock()
	err = q.change(pid, unix.EVFILT_PROC, unix.EV_ADD|unix.EV_ONESHOT, unix.NOTE_EXIT)
	if errors.Is(err, unix.ESRCH) { // gone, or a zombie
		go fn()
		return func() {}, nil
	}
	if err != nil {
		return nil, os.NewSyscallError("kevent", err)
	}
	if q.exits[pid] == nil {
		q.exits[pid] = map[*exitWatch]struct{}{}
	}
	q.exits[pid][w] = struct{}{}
	return func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		if _, ok := q.exits[pid][w]; !ok {
			return
		}
		delete(q.exits[pid], w)
		if len(q.exits[pid]) == 0 {
			delete(q.exits, pid)
			_ = q.change(pid, unix.EVFILT_PROC, unix.EV_DELETE, 0)
		}
	}, nil
}

// dirGone are the events after which a directory's descriptor no longer says
// what happens at its path.
const dirGone = unix.NOTE_DELETE | unix.NOTE_RENAME | unix.NOTE_REVOKE

// watchDirs watches a descriptor of each directory: NOTE_WRITE says that an
// entry was made, renamed or removed. fn is called after each change, gone
// once a directory went, after which the watch is to be replaced.
func watchDirs(dirs []string, fn, gone func()) (stop func(), err error) {
	q, err := events()
	if err != nil {
		return nil, err
	}
	var fds []int
	stop = func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		for _, fd := range fds {
			delete(q.dirs, fd)
			unix.Close(fd) // takes its filter out of the queue
		}
		fds = nil
	}
	for _, dir := range dirs {
		fd, err := unix.Open(dir, unix.O_EVTONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			stop()
			return nil, &os.PathError{Op: "open", Path: dir, Err: err}
		}
		q.mu.Lock()
		q.dirs[fd] = dirFuncs{fn: fn, gone: gone}
		fds = append(fds, fd)
		q.mu.Unlock()
		if err := q.change(fd, unix.EVFILT_VNODE, unix.EV_ADD|unix.EV_CLEAR, unix.NOTE_WRITE|dirGone); err != nil {
			stop()
			return nil, &os.PathError{Op: "kevent", Path: dir, Err: err}
		}
	}
	return stop, nil
}
