package spawn

import (
	"errors"
	"fmt"
	"os"
	"time"

	"devtools/internal/ai/store"
	"devtools/internal/platform"
)

// SpecTTL is how long a spawn spec holds its place of the quota without a
// live host. The spawning side waits 10 s for the child's hello (section
// 2 of the plan, "Launchers"); a child that has not taken its spec well
// after that will not, and its place goes back to the machine. The margin
// covers a slow start of a loaded machine, a launcher that answers late
// and a clock that steps a little.
const SpecTTL = 60 * time.Second

// QuotaWait bounds how long Reserve and Claim wait for the quota lock.
// The holder only counts files and writes one, a matter of milliseconds
// with the files the quota bounds; five seconds is for a machine that
// stalls, after which the spawn fails rather than hang its tool call.
const QuotaWait = 5 * time.Second

// quotaPoll is how often a waiter tries the quota lock again.
const quotaPoll = 5 * time.Millisecond

// ErrQuotaBusy is returned when the quota lock could not be taken within
// QuotaWait.
var ErrQuotaBusy = errors.New("spawn: the spawn quota is locked by another process")

// Reserve takes a place of the quota for spec and writes the spec that
// holds it. It refuses with ErrDepth when spec.Depth is beyond l.Depth,
// and then, under the quota lock, with ErrChildren when spec.Parent has
// l.Children spawned conversations live or about to start (a spec of an
// external caller, whose Parent is "", has no parent to count against),
// and with ErrMachineLimit when the machine has l.Machine of them.
// Otherwise it writes spec (store.WriteSpawnSpec) while it still holds the
// lock, so that no other reservation counts before the spec is there, and
// lets the lock go. Stale specs (SpecTTL) found on the way are removed. A
// count that cannot be complete is refused with ErrCensus. A spec that
// fails its Check is refused before the lock is taken.
func Reserve(d store.Dir, l Limits, spec *store.SpawnSpec) error {
	return reserve(d, l, spec, time.Now)
}

func reserve(d store.Dir, l Limits, spec *store.SpawnSpec, now func() time.Time) error {
	if err := spec.Check(); err != nil {
		return err
	}
	if spec.Depth > l.Depth {
		return fmt.Errorf("%w (depth %d, at most %d)", ErrDepth, spec.Depth, l.Depth)
	}
	lock, err := lockQuota(d)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := admit(d, l, spec.Parent, now()); err != nil {
		return err
	}
	return d.WriteSpawnSpec(spec)
}

// admit counts the spawned conversations (countSpawned, removing stale
// specs) and returns ErrChildren when parent, unless it is "", has
// l.Children of them, ErrMachineLimit when the machine has l.Machine, and
// nil when one more may start. The caller holds the quota lock, and keeps
// it until the place admit gave is held by a file the next count sees.
func admit(d store.Dir, l Limits, parent string, now time.Time) error {
	c, err := countSpawned(d, now, true)
	if err != nil {
		return err
	}
	if n := c.children[parent]; parent != "" && n >= l.Children {
		return fmt.Errorf("%w (%d live, at most %d)", ErrChildren, n, l.Children)
	}
	if c.spawned >= l.Machine {
		return fmt.Errorf("%w (%d live, at most %d)", ErrMachineLimit, c.spawned, l.Machine)
	}
	return nil
}

// Claim is how the host started for the spawned conversation id takes its
// spec: under the quota lock it takes the spec (store.TakeSpawnSpec, which
// removes it) and calls start with it, which writes the conversation's
// record (Origin spawn) and the host's run file, and only then lets the
// lock go. The place the spec held thus passes to the live host with no
// moment in which a Reserve could count neither. start must only write
// those files, not wait on the harness: every spawn on the machine waits
// for the lock meanwhile. Claim returns the spec it took, also when start
// failed (the spec is gone then, and the place with it); a spec that is
// not there, never written or taken already, is an error matching
// os.ErrNotExist, and start is not called. So is a spec older than
// SpecTTL, which Claim removes: the census stopped counting it at that
// age, so its place may have gone to another spawn, and the spawner that
// wrote it gave up on it long before.
func Claim(d store.Dir, id string, start func(*store.SpawnSpec) error) (*store.SpawnSpec, error) {
	return claim(d, id, start, time.Now)
}

func claim(d store.Dir, id string, start func(*store.SpawnSpec) error, now func() time.Time) (*store.SpawnSpec, error) {
	if !store.Valid(id) {
		return nil, fmt.Errorf("%w: %q", store.ErrInvalidID, id)
	}
	lock, err := lockQuota(d)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	written, err := d.SpawnSpecTime(id)
	if err != nil {
		return nil, err
	}
	if age := now().Sub(written); age > SpecTTL {
		d.RemoveSpawnSpec(id)
		return nil, fmt.Errorf("%w: the spawn spec of %s is %s old, more than %s", os.ErrNotExist, id, age.Round(time.Second), SpecTTL)
	}
	spec, err := d.TakeSpawnSpec(id)
	if err != nil {
		return nil, err
	}
	return spec, start(spec)
}

// Withdraw is how a spawner that gave up on the conversation id takes its
// spec back: under the quota lock, which Claim holds while it takes a spec
// and writes the record, it removes the spec when it is still there and
// says taken false, as no host can take it any more. A spec that is gone
// was taken (or, older than SpecTTL, dropped), and taken says whether the
// conversation's record exists: a host took the spec and may run. A record
// that cannot be read for another reason than its absence counts as
// taken, so that a caller never takes a running conversation for one that
// never started; so does an error of the lock, returned with taken true.
func Withdraw(d store.Dir, id string) (taken bool, err error) {
	if !store.Valid(id) {
		return false, fmt.Errorf("%w: %q", store.ErrInvalidID, id)
	}
	lock, err := lockQuota(d)
	if err != nil {
		return true, err
	}
	defer lock.Close()
	if _, err := d.SpawnSpecTime(id); err == nil {
		return false, d.RemoveSpawnSpec(id)
	}
	if _, err := d.ReadRecord(id); errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return true, nil
}

// Admit is how the host of a spawned conversation that is not live takes
// a place of the quota again when it is resumed: its spec was taken long
// ago, and while the conversation was stopped its place went back to the
// machine. Under the quota lock it counts the spawned conversations as
// Reserve does and refuses with ErrChildren when parent (the record's
// Parent, "" for an external caller's spawn) has l.Children of them live,
// and with ErrMachineLimit when the machine has l.Machine; otherwise it
// calls publish, which writes the conversation's record and the host's
// run file, and only then lets the lock go, so that the place passes to
// the live host as a claimed spec's does. The caller holds the
// conversation's lock, so no host of id is live and the count is of
// others. Depth is not checked again: the conversation has the depth it
// was spawned at. A resume that attaches to a host that runs already
// starts no host and takes no place. publish's error is returned as it
// is.
func Admit(d store.Dir, l Limits, id, parent string, publish func() error) error {
	if !store.Valid(id) {
		return fmt.Errorf("%w: %q", store.ErrInvalidID, id)
	}
	lock, err := lockQuota(d)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := admit(d, l, parent, time.Now()); err != nil {
		return err
	}
	return publish()
}

// lockQuota takes the exclusive flock of <state>/ai/quota.lock
// (platform.Lock), trying again every quotaPoll for up to QuotaWait, and
// returns the open file that holds it; closing the file, or the end of
// the process, lets it go. The state directory is made first (store.Dir.Make).
// The lock file stays when the lock is let go: removing a file another
// process may be about to lock would let two hold it.
func lockQuota(d store.Dir) (*os.File, error) {
	if err := d.Make(); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(QuotaWait)
	for {
		f, err := platform.Lock(d.QuotaLockPath())
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, platform.ErrLocked) {
			return nil, fmt.Errorf("spawn: the quota lock: %w", err)
		}
		left := time.Until(deadline)
		if left <= 0 {
			return nil, ErrQuotaBusy
		}
		time.Sleep(min(quotaPoll, left))
	}
}
