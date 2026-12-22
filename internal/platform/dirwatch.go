package platform

import (
	"sync"
	"time"
)

// DirWatch has the kernel say when the entries of directories change: a file
// is made, renamed or removed (inotify on Linux, kqueue on macOS). A file
// that is written in place says nothing; the files this is for are replaced
// by a rename.
type DirWatch struct {
	// C gets a value after a change. Changes that come before the last
	// value was taken are one value, so a reader that looks at the
	// directories after each value misses none.
	C <-chan struct{}

	c     chan struct{}
	every time.Duration
	dirs  []string

	mu     sync.Mutex
	closed bool
	n      int    // the registration in force
	stop   func() // ends it; nil before Start
}

// NewDirWatch is a watch of the directories dirs, not of what is below them,
// that Start begins. The kernel watches a directory and not its path, so one
// that is removed or renamed is a change, and its path is watched anew. While
// the kernel cannot watch one of them (it is missing, or the user has no
// watch or descriptor left), C gets a value every interval instead, so that
// its reader still sees every change, only later, and the watch is tried
// again each time.
func NewDirWatch(every time.Duration, dirs ...string) *DirWatch {
	c := make(chan struct{}, 1)
	return &DirWatch{C: c, c: c, every: every, dirs: dirs}
}

// WatchDirs is a NewDirWatch that has begun: every change after it returned
// is told.
func WatchDirs(every time.Duration, dirs ...string) *DirWatch {
	w := NewDirWatch(every, dirs...)
	w.Start()
	return w
}

// Start begins the watch, unless it began or was closed. It opens files, so
// it can block on a slow volume.
func (w *DirWatch) Start() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stop == nil && !w.closed && len(w.dirs) > 0 {
		w.register()
	}
}

// register has the kernel watch the directories, or a timer try it again.
// mu is held.
func (w *DirWatch) register() {
	w.n++
	n := w.n
	stop, err := watchDirs(w.dirs, w.Signal, func() { w.again(n) })
	if err != nil {
		t := time.AfterFunc(w.every, func() { w.again(n) })
		stop = func() { t.Stop() }
	}
	w.stop = stop
}

// again replaces the registration n, which no longer tells everything.
func (w *DirWatch) again(n int) {
	w.mu.Lock()
	if w.closed || w.n != n {
		w.mu.Unlock()
		return
	}
	w.stop()
	w.register()
	w.mu.Unlock()
	w.Signal() // what changed in between
}

// Signal puts a value into C as a change does, unless one waits there.
func (w *DirWatch) Signal() {
	select {
	case w.c <- struct{}{}:
	default:
	}
}

// Close ends the watch. C is not closed. A second call does nothing.
func (w *DirWatch) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.closed && w.stop != nil {
		w.stop()
	}
	w.closed = true
}
