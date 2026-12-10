package spawn

import (
	"errors"
	"testing"
	"time"

	"devtools/internal/ai/store"
	"devtools/internal/config"
)

func TestTheMachineLimitIsOnePerGiBCappedAt32(t *testing.T) {
	for _, c := range []struct {
		mem  uint64
		want int
	}{
		{8 * GiB, 8}, {16 * GiB, 16}, {48 * GiB, 32}, {64 * GiB, 32},
		{16*GiB - 1, 15}, {32 * GiB, 32}, {1 << 50, 32},
		{GiB - 1, 1}, {512 << 20, 1}, {0, 1},
	} {
		got := DefaultLimits(c.mem)
		want := Limits{Depth: 4, Children: 16, Machine: c.want, Rate: 10}
		if got != want {
			t.Errorf("DefaultLimits(%d bytes) = %+v, want %+v", c.mem, got, want)
		}
	}
	// The limits of this machine are the defaults of its memory.
	if l := Current(nil); l.Machine < 1 || l.Machine > MachineCap || l.Depth != DefaultDepth {
		t.Errorf("Current(nil) = %+v", l)
	}
}

func TestAnExplicitAiSpawnReplacesTheDefaults(t *testing.T) {
	small := DefaultLimits(8 * GiB)
	got := small.With(&config.AISpawn{Depth: 2, Children: 3, Machine: 40})
	// The machine limit is taken as written, above one per GiB and above
	// the cap of the default; a line of three numbers leaves the rate.
	if want := (Limits{Depth: 2, Children: 3, Machine: 40, Rate: 10}); got != want {
		t.Errorf("With = %+v, want %+v", got, want)
	}
	if got := small.With(nil); got != small {
		t.Errorf("With(nil) = %+v, want the defaults %+v", got, small)
	}
	if got := Current(&config.AISpawn{Depth: 1, Children: 1, Machine: 1}); got != (Limits{1, 1, 1, DefaultRate}) {
		t.Errorf("Current with a line = %+v", got)
	}
	// A line of four numbers sets the rate as well.
	if got := small.With(&config.AISpawn{Depth: 2, Children: 3, Machine: 40, Rate: 2}); got != (Limits{2, 3, 40, 2}) {
		t.Errorf("With a rate = %+v, want a rate of 2", got)
	}
	// Every rate a line allows is one the times of the rate can hold.
	if store.MaxSpawnTimes != config.MaxAISpawnRate {
		t.Errorf("store.MaxSpawnTimes = %d, config.MaxAISpawnRate = %d; want them equal", store.MaxSpawnTimes, config.MaxAISpawnRate)
	}
	// A spec of the deepest depth any line allows is one store accepts.
	if store.MaxSpawnDepth != config.MaxAISpawnDepth {
		t.Errorf("store.MaxSpawnDepth = %d, config.MaxAISpawnDepth = %d; want them equal", store.MaxSpawnDepth, config.MaxAISpawnDepth)
	}
}

func TestDepthBeyondTheLimitIsRefused(t *testing.T) {
	l := DefaultLimits(16 * GiB)
	for parent := 0; parent < l.Depth; parent++ {
		if err := l.CheckDepth(parent); err != nil {
			t.Errorf("CheckDepth(%d) = %v, want nil", parent, err)
		}
	}
	for _, parent := range []int{l.Depth, l.Depth + 1, -1} {
		if err := l.CheckDepth(parent); !errors.Is(err, ErrDepth) {
			t.Errorf("CheckDepth(%d) = %v, want ErrDepth", parent, err)
		}
	}

	// Reserve refuses a spec beyond the depth before it writes anything.
	d := testDir(t)
	spec := newSpec(store.NewID(), t.TempDir())
	spec.Depth = l.Depth + 1
	if err := Reserve(d, l, spec); !errors.Is(err, ErrDepth) {
		t.Errorf("Reserve at depth %d = %v, want ErrDepth", spec.Depth, err)
	}
	spec.Depth = l.Depth
	if err := Reserve(d, l, spec); err != nil {
		t.Errorf("Reserve at depth %d = %v, want nil", spec.Depth, err)
	}
	if list, _ := d.SpawnSpecs(); len(list) != 1 {
		t.Errorf("specs written: %+v, want the one at the limit", list)
	}
}

func TestASeventeenthLiveChildIsRefused(t *testing.T) {
	d := testDir(t)
	parent, other := store.NewID(), store.NewID()
	l := DefaultLimits(16 * GiB)
	l.Machine = 64
	// Fifteen live children, and neither a child of another conversation
	// nor one a user started counts, nor a child whose host is gone: its
	// run file names a pid of a process that ended (or another start
	// time).
	parents := []string{other, ""}
	for range l.Children - 1 {
		parents = append(parents, parent)
	}
	liveChildren(t, d, parents...)
	writeHost(t, d, store.NewID(), parent, 1<<22-1, 12345)
	if n, err := LiveChildren(d, parent); err != nil || n != l.Children-1 {
		t.Fatalf("LiveChildren = %d, %v; want %d", n, err, l.Children-1)
	}
	// The sixteenth child is reserved, and its spec counts at once.
	if err := Reserve(d, l, newSpec(parent, t.TempDir())); err != nil {
		t.Fatalf("the sixteenth child: %v", err)
	}
	if n, err := LiveChildren(d, parent); err != nil || n != l.Children {
		t.Fatalf("LiveChildren with the spec = %d, %v; want %d", n, err, l.Children)
	}
	if err := Reserve(d, l, newSpec(parent, t.TempDir())); !errors.Is(err, ErrChildren) {
		t.Errorf("the seventeenth child = %v, want ErrChildren", err)
	}
	// Another conversation still spawns.
	if err := Reserve(d, l, newSpec(other, t.TempDir())); err != nil {
		t.Errorf("a child of another conversation = %v, want nil", err)
	}
	if _, err := LiveChildren(d, "not-an-id"); !errors.Is(err, store.ErrInvalidID) {
		t.Errorf("LiveChildren of a bad id = %v, want ErrInvalidID", err)
	}
}

// fakeClock is a clock the test moves by hand.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time { return c.t }

func TestAnEleventhSpawnWithinAMinuteIsRefusedAndAllowedAfterIt(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)}
	r := NewRateLimiter(DefaultRate, clock.now)
	first := clock.t
	for i := range DefaultRate {
		if err := r.Allow(); err != nil {
			t.Fatalf("spawn %d: %v", i+1, err)
		}
		clock.t = clock.t.Add(5 * time.Second)
	}
	// 50 s after the first: the eleventh is refused, and a refusal takes
	// no place of the window.
	for range 3 {
		if err := r.Allow(); !errors.Is(err, ErrRate) {
			t.Fatalf("the eleventh spawn within a minute = %v, want ErrRate", err)
		}
	}
	// One minute after the first, the first has left the window and one
	// more is allowed, but not two.
	clock.t = first.Add(RateWindow)
	if err := r.Allow(); err != nil {
		t.Fatalf("a spawn a minute after the first: %v", err)
	}
	if err := r.Allow(); !errors.Is(err, ErrRate) {
		t.Fatalf("a second spawn then = %v, want ErrRate", err)
	}
	// Long after, the whole window is free again.
	clock.t = clock.t.Add(time.Hour)
	for i := range DefaultRate {
		if err := r.Allow(); err != nil {
			t.Fatalf("spawn %d an hour later: %v", i+1, err)
		}
	}
}
