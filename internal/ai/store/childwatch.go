package store

import (
	"context"
	"errors"
	"os"
	"slices"
	"sync"
	"syscall"
	"time"

	"devtools/internal/platform"
)

// ChildWatch lists the live children of one conversation (LiveChildren) and
// says when to list them again. Nothing looks at the directories meanwhile:
// the kernel says when a run file or a record was written or removed
// (platform.WatchDirs; both are written with a rename), and when the host of
// a child ended without removing its run file (platform.WatchExit).
//
// A machine has one watch per open view and one run file and record per
// conversation that runs, and each of them writes its record as its status
// changes, so a watch keeps what it read: List reads a file again only when
// it is another one than the last time, and looks at the others with a stat.
// What could not be read for want of descriptors or memory is a change
// childrenEvery later, since nothing else would say that it can be read now.
type ChildWatch struct {
	// C gets a value when the children may have changed since the last
	// List. It says nothing any more once the watch's context is done.
	C <-chan struct{}

	d      Dir
	parent string
	dirs   *platform.DirWatch

	mu      sync.Mutex
	started bool // the directories are watched
	closed  bool
	retry   bool // a read of the running List failed for a moment only
	runs    kept[RunFile]
	records kept[*Record]
	hosts   map[int]func() // the watches of the hosts of the children, by pid
}

// childrenEvery is how often the children are looked at on a system that
// cannot watch the directories or a host, and when a read is tried again.
const childrenEvery = time.Second

// WatchChildren watches the live children of the conversation parent until
// ctx is done. It touches no file and returns at once: the watch begins with
// the first List, and the changes since that one are told.
func (d Dir) WatchChildren(ctx context.Context, parent string) *ChildWatch {
	w := &ChildWatch{d: d, parent: parent, dirs: platform.NewDirWatch(childrenEvery, d.Run(), d.Conversations()), hosts: map[int]func(){}}
	w.C = w.dirs.C
	context.AfterFunc(ctx, w.close)
	return w
}

func (w *ChildWatch) close() {
	w.dirs.Close()
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	for pid, stop := range w.hosts {
		stop()
		delete(w.hosts, pid)
	}
}

// List returns the live children as they are now, as LiveChildren does. The
// records are the watch's: they are not to be changed.
func (w *ChildWatch) List(ctx context.Context) ([]LiveChild, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.started && !w.closed {
		w.started = true
		_ = w.d.Make() // a directory that is missing cannot be watched
		w.dirs.Start()
	}
	w.retry = false
	w.runs.begin()
	w.records.begin()
	kids, err := w.d.liveChildren(ctx, w.parent, childReader{
		run: func(path string) (RunFile, error) {
			rf, err := w.runs.read(path, func() (RunFile, error) { return readRunFile(path) })
			w.failed(err)
			return rf, err
		},
		record: func(id string) (*Record, error) {
			rec, err := w.records.read(w.d.RecordPath(id), func() (*Record, error) { return w.d.ReadRecord(id) })
			w.failed(err)
			return rec, err
		},
		running: func(pid int, start int64) (bool, error) {
			ok, err := platform.Running(pid, start)
			w.failed(err)
			return ok, err
		},
	})
	if w.retry && !w.closed {
		time.AfterFunc(childrenEvery, w.dirs.Signal)
	}
	if err != nil {
		return nil, err // cut short: what was not looked at stays kept
	}
	w.runs.end()
	w.records.end()
	w.watchHosts(kids)
	return kids, nil
}

// failed notes a read that failed for a moment only. mu is held.
func (w *ChildWatch) failed(err error) {
	if slices.ContainsFunc(passing, func(e syscall.Errno) bool { return errors.Is(err, e) }) {
		w.retry = true
	}
}

// passing are the errors of a read that may work a moment later.
var passing = []syscall.Errno{syscall.EMFILE, syscall.ENFILE, syscall.ENOMEM, syscall.EAGAIN, syscall.EINTR}

// readRunFile is ReadRunFile, which the tests make fail.
var readRunFile = ReadRunFile

// watchHosts watches the hosts of kids, and no other. mu is held.
func (w *ChildWatch) watchHosts(kids []LiveChild) {
	if w.closed {
		return
	}
	want := map[int]bool{}
	for _, k := range kids {
		want[k.Run.Pid] = true
	}
	for pid, stop := range w.hosts {
		if !want[pid] {
			stop()
			delete(w.hosts, pid)
		}
	}
	for pid := range want {
		if w.hosts[pid] != nil {
			continue
		}
		stop, err := platform.WatchExit(pid, func() {
			w.mu.Lock()
			delete(w.hosts, pid)
			w.mu.Unlock()
			w.dirs.Signal()
		})
		if err != nil {
			t := time.AfterFunc(childrenEvery, func() {
				w.mu.Lock()
				delete(w.hosts, pid)
				w.mu.Unlock()
				w.dirs.Signal()
			})
			stop = func() { t.Stop() }
		}
		w.hosts[pid] = stop
	}
}

// kept holds what was read of files, by path, with the file it was read
// from. Files not read between begin and end are dropped.
type kept[T any] struct {
	files map[string]keptFile[T]
	used  map[string]bool
}

type keptFile[T any] struct {
	fi os.FileInfo
	v  T
}

func (k *kept[T]) begin() {
	k.used = map[string]bool{}
	if k.files == nil {
		k.files = map[string]keptFile[T]{}
	}
}

func (k *kept[T]) end() {
	for path := range k.files {
		if !k.used[path] {
			delete(k.files, path)
		}
	}
}

// read returns what read gives for the file at path, or gave when the file
// is still the one it read then: every write makes another file. A read that
// failed is not kept.
func (k *kept[T]) read(path string, read func() (T, error)) (T, error) {
	k.used[path] = true
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() {
		delete(k.files, path)
		return read()
	}
	if f, ok := k.files[path]; ok && os.SameFile(f.fi, fi) && f.fi.ModTime().Equal(fi.ModTime()) && f.fi.Size() == fi.Size() {
		return f.v, nil
	}
	// The stat is from before the read: a file that comes between the two
	// is read again the next time.
	v, err := read()
	if err != nil {
		delete(k.files, path)
		return v, err
	}
	k.files[path] = keptFile[T]{fi: fi, v: v}
	return v, nil
}
