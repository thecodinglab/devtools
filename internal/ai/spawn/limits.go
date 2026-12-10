package spawn

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"time"

	"devtools/internal/ai/store"
	"devtools/internal/config"
	"devtools/internal/platform"
)

// Limits are the limits on spawned conversations (the package comment).
// Every field is at least 1 in a value DefaultLimits or With returns.
type Limits struct {
	// Depth is the greatest depth a spawned conversation may have.
	Depth int
	// Children is how many spawned conversations one conversation may
	// have live, or about to start, at once.
	Children int
	// Machine is how many spawned conversations may be live, or about to
	// start, on the machine at once.
	Machine int
	// Rate is how many conversations one conversation may spawn within
	// RateWindow.
	Rate int
}

// The defaults of section 9 of the plan. MachineCap is the per-machine
// limit on a machine of 32 GiB or more; below that the limit is one per
// GiB (GiB).
const (
	DefaultDepth    = 4
	DefaultChildren = 16
	MachineCap      = 32
	DefaultRate     = 10
	GiB             = 1 << 30
	RateWindow      = time.Minute
)

// fallbackMemory is the memory Current assumes when the system does not
// say how much it has: 8 GiB, the smallest machine the defaults were
// reasoned about, so that the limit is 8 rather than the full 32.
const fallbackMemory = 8 * GiB

// DefaultLimits returns the default limits of a machine with mem bytes of
// physical memory: depth 4, 16 children per conversation, 10 spawns a
// minute, and one spawned conversation per whole GiB, at least 1 and at
// most MachineCap.
func DefaultLimits(mem uint64) Limits {
	return Limits{
		Depth:    DefaultDepth,
		Children: DefaultChildren,
		Machine:  int(max(1, min(MachineCap, mem/GiB))),
		Rate:     DefaultRate,
	}
}

// With returns l with the limits an `ai-spawn` line names put in their
// place: depth, children and machine, each as written, the machine limit
// even above one per GiB, and the rate when the line gives one (a Rate of
// 0 is a line of three numbers, which leaves the rate as it is). A nil
// line changes nothing.
func (l Limits) With(a *config.AISpawn) Limits {
	if a == nil {
		return l
	}
	l.Depth, l.Children, l.Machine = a.Depth, a.Children, a.Machine
	if a.Rate > 0 {
		l.Rate = a.Rate
	}
	return l
}

// Current returns the limits of this machine: the defaults for its
// physical memory (platform.PhysicalMemory, or 8 GiB when the system does
// not say), with the config's `ai-spawn` line, nil for none, in place.
func Current(a *config.AISpawn) Limits {
	mem, err := platform.PhysicalMemory()
	if err != nil {
		mem = fallbackMemory
	}
	return DefaultLimits(mem).With(a)
}

// The errors of the limits. Each is returned wrapped, with the limit that
// was reached; errors.Is tells them apart.
var (
	ErrDepth        = errors.New("spawn: the conversation is too deep to spawn another")
	ErrChildren     = errors.New("spawn: the conversation has as many spawned conversations live as it may")
	ErrMachineLimit = errors.New("spawn: the machine has as many spawned conversations live as it may")
	ErrRate         = errors.New("spawn: the conversation has spawned as many conversations this minute as it may")
	// ErrCensus is the error of a count of the spawned conversations that
	// cannot be complete: a run or spawn directory of more names than are
	// read (store.ErrTooManyFiles), or a live host whose record cannot be
	// read, so that whether it was spawned, and by whom, is unknown. The
	// quota refuses then rather than let a spawn through on too low a
	// count.
	ErrCensus = errors.New("spawn: the spawned conversations of the machine cannot all be counted")
)

// CheckDepth returns nil when a conversation of depth parentDepth may
// spawn one, whose depth would be parentDepth+1, and ErrDepth when that
// is beyond l.Depth.
func (l Limits) CheckDepth(parentDepth int) error {
	if parentDepth < 0 || parentDepth+1 > l.Depth {
		return fmt.Errorf("%w (depth %d, at most %d)", ErrDepth, parentDepth+1, l.Depth)
	}
	return nil
}

// LiveChildren returns how many spawned conversations of the conversation
// parent are live (a record whose Parent is parent, of a live host) or
// about to start (a spec naming parent, younger than SpecTTL). It takes
// no lock, so the count may be stale by the time it returns; Reserve
// counts again under the quota lock before it lets a spawn through.
func LiveChildren(d store.Dir, parent string) (int, error) {
	if !store.Valid(parent) {
		return 0, fmt.Errorf("%w: %q", store.ErrInvalidID, parent)
	}
	c, err := countSpawned(d, time.Now(), false)
	if err != nil {
		return 0, err
	}
	return c.children[parent], nil
}

// census is what countSpawned counts: the spawned conversations live or
// about to start on the machine, and of those, how many each parent has.
type census struct {
	spawned  int
	children map[string]int
}

// countSpawned counts the spawned conversations of d at now: each live
// host (liveHosts) whose record says it was spawned, and each spec at most
// SpecTTL old whose conversation has no live host yet. A spec older than
// that is stale: the spawn that wrote it gave up long before (it waits 10
// s for the child), and it is passed over; with removeStale, which only a
// holder of the quota lock may set, it is removed. A fresh spec that
// cannot be read counts for the machine but for no parent, and so do the
// spawns of an external caller, which have no parent (Parent "").
//
// The count is complete or an error matching ErrCensus: a run or spawn
// directory of more names than store reads of it, and a live host whose
// record is there but cannot be read (larger than store.MaxRecord, or not
// a record), whose origin and parent are unknown, refuse rather than
// count too few. A live host without a record is not counted: a host
// writes its record before its run file, and removes a new
// conversation's record only on its way out of a failed start.
func countSpawned(d store.Dir, now time.Time, removeStale bool) (census, error) {
	c := census{children: map[string]int{}}
	live, err := liveHosts(d)
	if err != nil {
		return census{}, incomplete(err)
	}
	for _, id := range live {
		r, err := d.ReadRecord(id)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return census{}, fmt.Errorf("%w: the record of the live conversation %s: %v", ErrCensus, id, err)
		}
		if r.Origin != store.OriginSpawn {
			continue
		}
		c.spawned++
		if r.Parent != "" {
			c.children[r.Parent]++
		}
	}
	specs, err := d.SpawnSpecs()
	if err != nil {
		return census{}, incomplete(err)
	}
	for _, p := range specs {
		if _, ok := slices.BinarySearch(live, p.ID); ok {
			continue
		}
		if now.Sub(p.Modified) > SpecTTL {
			if removeStale {
				d.RemoveSpawnSpec(p.ID)
			}
			continue
		}
		c.spawned++
		if s, err := d.ReadSpawnSpec(p.ID); err == nil && s.Parent != "" {
			c.children[s.Parent]++
		}
	}
	return c, nil
}

// incomplete wraps an error of store.ErrTooManyFiles in ErrCensus as
// well, and returns any other error as it is.
func incomplete(err error) error {
	if errors.Is(err, store.ErrTooManyFiles) {
		return fmt.Errorf("%w: %w", ErrCensus, err)
	}
	return err
}

// liveHosts returns the ids of the conversations whose host is live, each
// once and in order: those of a run file whose pid is a process with the
// start time the file recorded, as the index and resume.AI take a run
// file. A run file left by a killed host names a pid that is gone, or that
// another process has now with another start time, and does not count;
// nor does one whose host could not read its own start time (0). A run
// directory of more names than store reads is an error (store.EveryRun).
// The conversation's lock is not tried: a try that took it, however
// briefly, could make a host that starts at that moment fail to take it.
func liveHosts(d store.Dir) ([]string, error) {
	runs, err := d.EveryRun()
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, r := range runs {
		if r.HostStart == 0 {
			continue
		}
		if start, err := platform.StartTime(r.Pid); err == nil && start == r.HostStart {
			ids = append(ids, r.ID)
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids), nil
}

// RateLimiter is the spawn rate limit of an external caller (a claude or
// codex the user configured with `devtools ai mcp`): at most its limit of
// spawns within any RateWindow, a sliding window. An external caller is no
// conversation and has no id to keep its times under, so its `devtools ai
// mcp` process keeps them, and the count starts afresh with a new one. A
// conversation's rate is AllowRate's, kept in the state directory. It is
// safe for concurrent use.
type RateLimiter struct {
	mu    sync.Mutex
	limit int
	now   func() time.Time
	// recent holds the times of the spawns allowed within the last
	// RateWindow (windowed); never more than limit of them.
	recent []time.Time
}

// NewRateLimiter returns a limiter of limit spawns a RateWindow (at least
// 1) that reads the time from now, time.Now when now is nil.
func NewRateLimiter(limit int, now func() time.Time) *RateLimiter {
	if now == nil {
		now = time.Now
	}
	return &RateLimiter{limit: max(1, limit), now: now}
}

// Allow takes one spawn of the window and returns nil, or returns ErrRate,
// taking nothing, when the window holds limit spawns already; the error
// says how long until the oldest of them leaves it.
func (r *RateLimiter) Allow() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	recent, err := admitRate(r.recent, r.limit, r.now())
	r.recent = recent
	return err
}

// AllowRate is the spawn rate limit of the conversation id: at most limit
// spawns (at least 1) within any RateWindow, a sliding window. Under the
// quota lock it reads the times of the conversation's recent spawns
// (store.SpawnTimes), and either adds now and writes them back, returning
// nil, or returns ErrRate, taking nothing, when the window holds limit
// spawns already; the error says how long until the oldest of them leaves
// it. The times live in the state directory rather than in the host, so a
// conversation whose host ends and is resumed within the minute is held to
// the same window. Times that cannot be read count as none: the file is
// written only here, under the lock, and one that went bad would otherwise
// stop the conversation's spawns for good; it is written anew.
func AllowRate(d store.Dir, id string, limit int, now time.Time) error {
	if !store.Valid(id) {
		return fmt.Errorf("%w: %q", store.ErrInvalidID, id)
	}
	limit = max(1, min(limit, store.MaxSpawnTimes))
	lock, err := lockQuota(d)
	if err != nil {
		return err
	}
	defer lock.Close()
	recent, _ := d.SpawnTimes(id)
	kept, err := admitRate(recent, limit, now)
	if err != nil {
		return err
	}
	return d.WriteSpawnTimes(id, kept)
}

// admitRate is the sliding window of the rate limits: of recent, the
// times of earlier spawns, it keeps those within RateWindow of t
// (windowed), and adds t when fewer than limit are left, or returns
// ErrRate with the times kept. The times it returns are at most limit.
func admitRate(recent []time.Time, limit int, t time.Time) ([]time.Time, error) {
	kept := windowed(recent, t)
	if len(kept) >= limit {
		oldest := slices.MinFunc(kept, func(a, b time.Time) int { return a.Compare(b) })
		wait := max(0, RateWindow-t.Sub(oldest))
		return kept, fmt.Errorf("%w (%d a minute; the next in %s)", ErrRate, limit, wait.Round(time.Second))
	}
	return append(kept, t), nil
}

// windowed returns the times of recent less than RateWindow before t, in
// their order. A time after t is kept as well while it is less than
// RateWindow after it, so that a clock that steps back a little does not
// open the window; one further ahead, of a clock that stepped back far,
// is dropped rather than hold the window shut until the clock catches up.
func windowed(recent []time.Time, t time.Time) []time.Time {
	var kept []time.Time
	for _, at := range recent {
		if d := t.Sub(at); d < RateWindow && d > -RateWindow {
			kept = append(kept, at)
		}
	}
	return kept
}
