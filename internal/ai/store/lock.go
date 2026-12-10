package store

import (
	"errors"
	"fmt"
	"os"
	"time"

	"devtools/internal/platform"
)

// ErrBusy is returned when another host holds the lock of a conversation.
var ErrBusy = errors.New("store: another host runs this conversation")

// ResumeWait is how long `devtools ai resume` waits for the lock of a
// conversation that has no endpoint. After a cold restart the new server's
// resumed pane may run `ai resume` while the old host is still stopping;
// its stop sequence is bounded by two waits of 200 ms plus the reap, so
// two seconds cover it with room (section 2, "A host that is still
// stopping").
const ResumeWait = 2 * time.Second

// lockPoll is how often LockWait tries the lock again.
const lockPoll = 20 * time.Millisecond

// Lock is a held conversation lock, an exclusive flock on
// conversations/<id>.lock through platform.Lock. It is released by
// Release or by the death of the process that holds it; views take no
// lock.
type Lock struct {
	f *os.File
}

// Lock takes the lock of the conversation id without waiting. It returns
// ErrBusy when another host, in this process or another, holds it.
func (d Dir) Lock(id string) (*Lock, error) { return d.LockWait(id, 0) }

// LockWait takes the lock of the conversation id, trying again for up to
// wait while another host holds it, and returns ErrBusy when the wait ran
// out. The conversations directory must exist (Make).
func (d Dir) LockWait(id string, wait time.Duration) (*Lock, error) {
	if err := checkID(id); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	for {
		f, err := platform.Lock(d.LockPath(id))
		if err == nil {
			return &Lock{f: f}, nil
		}
		if !errors.Is(err, platform.ErrLocked) {
			return nil, fmt.Errorf("store: the lock of %s: %w", id, err)
		}
		left := time.Until(deadline)
		if left <= 0 {
			return nil, ErrBusy
		}
		time.Sleep(min(lockPoll, left))
	}
}

// Release frees the lock. A second call does nothing.
func (l *Lock) Release() {
	if l != nil && l.f != nil {
		l.f.Close()
		l.f = nil
	}
}
