package harness

import (
	"os"
	"sort"
	"sync"
)

// DebugEnv names the variable that turns on the debug views of devtools ai:
// unknown frames are then kept in a Ring as well as counted, and debug
// notices are shown.
const DebugEnv = "DEVTOOLS_AI_DEBUG"

// Debug reports whether DebugEnv is set to anything but "" or "0".
func Debug() bool {
	v := os.Getenv(DebugEnv)
	return v != "" && v != "0"
}

// The sizes of the rings a driver keeps: the newest 64 KiB of the
// harness's stderr, and, under DebugEnv, the newest 256 KiB of the frames
// it did not know.
const (
	StderrRing  = 64 << 10
	UnknownRing = 256 << 10
)

// Ring keeps the newest bytes written to it, at most its size; older ones
// are dropped. It is safe for concurrent use: stderr is drained into it on
// a goroutine of its own while the session reads it for a notice.
type Ring struct {
	mu    sync.Mutex
	buf   []byte
	next  int   // where the next byte goes
	full  bool  // buf has been filled once, so buf[next:] is older than buf[:next]
	total int64 // every byte ever written
}

// NewRing returns a Ring of size bytes; size must be positive.
func NewRing(size int) *Ring {
	if size <= 0 {
		panic("harness: a ring needs a positive size")
	}
	return &Ring{buf: make([]byte, size)}
}

// Write keeps the newest bytes of p. It never fails.
func (r *Ring) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := len(p)
	if n == 0 {
		return 0, nil
	}
	r.total += int64(n)
	if n >= len(r.buf) {
		copy(r.buf, p[n-len(r.buf):])
		r.next, r.full = 0, true
		return n, nil
	}
	c := copy(r.buf[r.next:], p)
	if c < n {
		copy(r.buf, p[c:])
		r.full = true
	}
	r.next = (r.next + n) % len(r.buf)
	if r.next == 0 {
		r.full = true
	}
	return n, nil
}

// Bytes returns a copy of the bytes kept, oldest first.
func (r *Ring) Bytes() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.full {
		return append([]byte(nil), r.buf[:r.next]...)
	}
	out := make([]byte, 0, len(r.buf))
	out = append(out, r.buf[r.next:]...)
	return append(out, r.buf[:r.next]...)
}

// Total returns how many bytes were ever written; Total minus the length of
// Bytes were dropped.
func (r *Ring) Total() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.total
}

// Frames counts the frames a driver read, by kind (claude's type and
// subtype, codex's method), and the frames it did not know: those are
// tolerated and counted, never fatal (section 4, What every driver does).
// Under DebugEnv the unknown frames are kept in a Ring of UnknownRing
// bytes, one per line. At most maxKinds kinds of at most maxKindLen bytes
// are counted by name; the rest, and longer kinds, are counted under
// "other", so a harness that invents a new kind per frame, or a long one,
// cannot grow the map. It is safe for concurrent use.
type Frames struct {
	mu      sync.Mutex
	known   int64
	unknown int64
	kinds   map[string]int64
	kept    *Ring
}

// maxKinds bounds the kinds Frames counts by name, and maxKindLen the
// length of a kind it keeps: the kinds come off the wire.
const (
	maxKinds   = 256
	maxKindLen = 128
)

// NewFrames returns a counter; keep makes it keep the unknown frames.
func NewFrames(keep bool) *Frames {
	f := &Frames{kinds: make(map[string]int64)}
	if keep {
		f.kept = NewRing(UnknownRing)
	}
	return f
}

// Known counts a frame the driver understood.
func (f *Frames) Known(kind string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.known++
	f.count(kind)
}

// Unknown counts a frame the driver did not understand, and keeps line
// when the counter keeps frames.
func (f *Frames) Unknown(kind string, line []byte) {
	f.mu.Lock()
	f.unknown++
	f.count(kind)
	kept := f.kept
	f.mu.Unlock()
	if kept != nil {
		kept.Write(line)
		kept.Write([]byte{'\n'})
	}
}

func (f *Frames) count(kind string) {
	if len(kind) > maxKindLen {
		kind = "other"
	}
	if _, ok := f.kinds[kind]; !ok && len(f.kinds) >= maxKinds {
		kind = "other"
	}
	f.kinds[kind]++
}

// FrameCounts is a snapshot of a Frames.
type FrameCounts struct {
	Known, Unknown int64
	Kinds          []KindCount // by count, most first, then by name
}

// KindCount is the count of one kind of frame.
type KindCount struct {
	Kind  string
	Count int64
}

// Counts returns the counts so far.
func (f *Frames) Counts() FrameCounts {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := FrameCounts{Known: f.known, Unknown: f.unknown}
	for k, n := range f.kinds {
		c.Kinds = append(c.Kinds, KindCount{k, n})
	}
	sort.Slice(c.Kinds, func(i, j int) bool {
		if c.Kinds[i].Count != c.Kinds[j].Count {
			return c.Kinds[i].Count > c.Kinds[j].Count
		}
		return c.Kinds[i].Kind < c.Kinds[j].Kind
	})
	return c
}

// Kept returns the unknown frames kept, oldest first, or nil when the
// counter keeps none.
func (f *Frames) Kept() []byte {
	if f.kept == nil {
		return nil
	}
	return f.kept.Bytes()
}
