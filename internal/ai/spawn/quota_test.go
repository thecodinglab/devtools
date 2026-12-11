package spawn

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"devtools/internal/ai/store"
	"devtools/internal/platform"
	"devtools/internal/testkit"
)

func TestAStaleSpecNoLongerHoldsAReservation(t *testing.T) {
	d := testDir(t)
	l := Limits{Depth: DefaultDepth, Children: DefaultChildren, Machine: 2, Rate: DefaultRate}
	old, young := newSpec(store.NewID(), t.TempDir()), newSpec(store.NewID(), t.TempDir())
	for _, s := range []*store.SpawnSpec{old, young} {
		if err := Reserve(d, l, s); err != nil {
			t.Fatal(err)
		}
	}
	if err := Reserve(d, l, newSpec(store.NewID(), t.TempDir())); !errors.Is(err, ErrMachineLimit) {
		t.Fatalf("a third spawn with two fresh specs = %v, want ErrMachineLimit", err)
	}
	// The older spec has outlived SpecTTL: its child never came. Its
	// place is free again and the spec is removed; the younger one holds
	// its place still.
	past := time.Now().Add(-SpecTTL - time.Second)
	if err := os.Chtimes(d.SpawnSpecPath(old.ID), past, past); err != nil {
		t.Fatal(err)
	}
	third := newSpec(store.NewID(), t.TempDir())
	if err := Reserve(d, l, third); err != nil {
		t.Fatalf("a spawn with one stale spec: %v", err)
	}
	if _, err := os.Lstat(d.SpawnSpecPath(old.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the stale spec is left: %v", err)
	}
	if err := Reserve(d, l, newSpec(store.NewID(), t.TempDir())); !errors.Is(err, ErrMachineLimit) {
		t.Errorf("a spawn with the young spec and the third = %v, want ErrMachineLimit", err)
	}
	// A stale spec cannot be claimed any more.
	if _, err := Claim(d, old.ID, func(*store.SpawnSpec) error { return nil }); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("claiming the stale spec = %v, want os.ErrNotExist", err)
	}
}

func TestAClaimedSpecPassesItsPlaceToTheLiveHost(t *testing.T) {
	d := testDir(t)
	l := Limits{Depth: DefaultDepth, Children: DefaultChildren, Machine: 2, Rate: DefaultRate}
	// A conversation the user started is live and takes no place.
	liveChildren(t, d, "")
	parent := store.NewID()
	spec := newSpec(parent, t.TempDir())
	if err := Reserve(d, l, spec); err != nil {
		t.Fatal(err)
	}
	pid, start := startIdle(t)
	got, err := Claim(d, spec.ID, func(s *store.SpawnSpec) error {
		writeHost(t, d, s.ID, s.Parent, pid, start)
		return nil
	})
	if err != nil || got.ID != spec.ID || got.Prompt != spec.Prompt {
		t.Fatalf("Claim = %+v, %v", got, err)
	}
	if list, _ := d.SpawnSpecs(); len(list) != 0 {
		t.Errorf("the spec is left after the claim: %+v", list)
	}
	// The live child holds one place and its parent one child; the
	// machine has one place left.
	if n, err := LiveChildren(d, parent); err != nil || n != 1 {
		t.Errorf("LiveChildren = %d, %v; want 1", n, err)
	}
	if err := Reserve(d, l, newSpec(store.NewID(), t.TempDir())); err != nil {
		t.Fatalf("the second place: %v", err)
	}
	if err := Reserve(d, l, newSpec(store.NewID(), t.TempDir())); !errors.Is(err, ErrMachineLimit) {
		t.Errorf("a third spawn = %v, want ErrMachineLimit", err)
	}
	// A run file whose pid now belongs to a process that started at
	// another time is not the host: the place is free again.
	if err := d.WriteRunFile(pid, store.RunFile{ID: spec.ID, HostStart: start + 1}); err != nil {
		t.Fatal(err)
	}
	if err := Reserve(d, l, newSpec(store.NewID(), t.TempDir())); err != nil {
		t.Errorf("a spawn once the run file names another process: %v", err)
	}
	// A claim of an id that is not one is refused before any lock.
	if _, err := Claim(d, "../x", nil); !errors.Is(err, store.ErrInvalidID) {
		t.Errorf("Claim of a bad id = %v, want ErrInvalidID", err)
	}
}

func TestConcurrentReservationsNeverExceedTheMachineLimit(t *testing.T) {
	const racers, limit = 12, 5
	d := testDir(t)
	start := filepath.Join(t.TempDir(), "go")
	argv, env := testkit.HelperCommand(helperReserve, d.Root(), strconv.Itoa(limit), start)
	cmds := make([]*exec.Cmd, racers)
	for i := range cmds {
		cmds[i] = exec.Command(argv[0], argv[1:]...)
		cmds[i].Env = testkit.CleanEnv(t.TempDir(), env...)
		cmds[i].Stderr = os.Stderr
		if err := cmds[i].Start(); err != nil {
			t.Fatal(err)
		}
	}
	// Every racer waits for the start file, so the reservations overlap.
	if err := os.WriteFile(start, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	won, full := 0, 0
	for _, cmd := range cmds {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := cmd.Wait()
			mu.Lock()
			defer mu.Unlock()
			var exit *exec.ExitError
			switch {
			case err == nil:
				won++
			case errors.As(err, &exit) && exit.ExitCode() == reserveFull:
				full++
			default:
				t.Errorf("a racer failed: %v", err)
			}
		}()
	}
	wg.Wait()
	if won != limit || full != racers-limit {
		t.Errorf("%d reserved and %d were refused, want %d and %d", won, full, limit, racers-limit)
	}
	if list, err := d.SpawnSpecs(); err != nil || len(list) != limit {
		t.Errorf("%d specs written (%v), want %d", len(list), err, limit)
	}
}

func TestAnExpiredSpecIsNotClaimedEvenWithoutAReservationBetween(t *testing.T) {
	d := testDir(t)
	l := Limits{Depth: DefaultDepth, Children: DefaultChildren, Machine: 2, Rate: DefaultRate}
	spec := newSpec(store.NewID(), t.TempDir())
	if err := Reserve(d, l, spec); err != nil {
		t.Fatal(err)
	}
	// The spawner gave up on the child long ago, and no reservation has
	// swept the spec since: it is still on disk when the child comes.
	past := time.Now().Add(-SpecTTL - time.Second)
	if err := os.Chtimes(d.SpawnSpecPath(spec.ID), past, past); err != nil {
		t.Fatal(err)
	}
	started := false
	got, err := Claim(d, spec.ID, func(*store.SpawnSpec) error { started = true; return nil })
	if !errors.Is(err, os.ErrNotExist) || got != nil {
		t.Fatalf("claiming an expired spec = %+v, %v; want os.ErrNotExist", got, err)
	}
	if started {
		t.Error("the host of an expired spec was started")
	}
	if _, err := os.Lstat(d.SpawnSpecPath(spec.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the expired spec is left: %v", err)
	}
	// A spec just inside its time is claimed.
	young := newSpec(store.NewID(), t.TempDir())
	if err := Reserve(d, l, young); err != nil {
		t.Fatal(err)
	}
	if _, err := claim(d, young.ID, func(*store.SpawnSpec) error { return nil }, func() time.Time { return time.Now().Add(SpecTTL - time.Second) }); err != nil {
		t.Errorf("claiming a spec within SpecTTL: %v", err)
	}
}

// fillDir puts n empty files of names no reader takes for its own into
// dir, which it makes.
func fillDir(t *testing.T, dir string, n int) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := range n {
		if err := os.WriteFile(filepath.Join(dir, "stray-"+strconv.Itoa(i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestADirectoryOfMoreNamesThanAreReadRefusesTheSpawn(t *testing.T) {
	l := Limits{Depth: DefaultDepth, Children: DefaultChildren, Machine: 8, Rate: DefaultRate}
	for _, c := range []struct {
		name string
		dir  func(store.Dir) string
	}{{"run", store.Dir.Run}, {"spawn", store.Dir.Spawn}} {
		d := testDir(t)
		// A live child would hide among the names beyond the cap, and
		// the count would be too low: the reservation is refused.
		fillDir(t, c.dir(d), 4097)
		spec := newSpec(store.NewID(), t.TempDir())
		if err := Reserve(d, l, spec); !errors.Is(err, ErrCensus) || !errors.Is(err, store.ErrTooManyFiles) {
			t.Errorf("a spawn with a %s directory of 4097 names = %v, want ErrCensus", c.name, err)
		}
		if _, err := os.Lstat(d.SpawnSpecPath(spec.ID)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a refused spawn with a full %s directory wrote its spec: %v", c.name, err)
		}
		if _, err := LiveChildren(d, store.NewID()); !errors.Is(err, ErrCensus) {
			t.Errorf("LiveChildren with a full %s directory = %v, want ErrCensus", c.name, err)
		}
		// At the cap the count is complete.
		if err := os.Remove(filepath.Join(c.dir(d), "stray-0")); err != nil {
			t.Fatal(err)
		}
		if c.name == "spawn" {
			if err := os.Remove(filepath.Join(c.dir(d), "stray-1")); err != nil {
				t.Fatal(err) // room for the spec of the spawn
			}
		}
		if err := Reserve(d, l, spec); err != nil {
			t.Errorf("a spawn with a %s directory at the cap: %v", c.name, err)
		}
	}
}

func TestALiveHostWhoseRecordCannotBeReadRefusesTheSpawn(t *testing.T) {
	d := testDir(t)
	l := Limits{Depth: DefaultDepth, Children: DefaultChildren, Machine: 8, Rate: DefaultRate}
	pid, start := startIdle(t)
	id := store.NewID()
	writeHost(t, d, id, store.NewID(), pid, start)
	// The record has grown past what ReadRecord reads: whether the host
	// was spawned, and by whom, is unknown, and a spawn is refused rather
	// than count it as none.
	big := fmt.Sprintf(`{"id":%q,"origin":"spawn","title":%q}`, id, strings.Repeat("x", store.MaxRecord))
	if err := os.WriteFile(d.RecordPath(id), []byte(big), 0o600); err != nil {
		t.Fatal(err)
	}
	spec := newSpec(store.NewID(), t.TempDir())
	if err := Reserve(d, l, spec); !errors.Is(err, ErrCensus) {
		t.Fatalf("a spawn beside a live host of an unreadable record = %v, want ErrCensus", err)
	}
	if _, err := os.Lstat(d.SpawnSpecPath(spec.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the refused spawn wrote its spec: %v", err)
	}
	// A live host whose record is gone, one stopping after a failed start,
	// is not counted and refuses nothing.
	if err := os.Remove(d.RecordPath(id)); err != nil {
		t.Fatal(err)
	}
	if err := Reserve(d, l, spec); err != nil {
		t.Errorf("a spawn beside a live host without a record: %v", err)
	}
}

func TestAResumedSpawnedConversationTakesAPlaceUnderTheLimits(t *testing.T) {
	d := testDir(t)
	parent := store.NewID()
	l := Limits{Depth: DefaultDepth, Children: 1, Machine: 1, Rate: DefaultRate}
	// A was spawned and stopped; B took the machine's one place since.
	a := store.NewID()
	liveChildren(t, d, store.NewID())
	published := false
	publish := func() error { published = true; return nil }
	if err := Admit(d, l, a, parent, publish); !errors.Is(err, ErrMachineLimit) {
		t.Fatalf("resuming A with the machine full = %v, want ErrMachineLimit", err)
	}
	// With room on the machine, the parent's one child holds its place.
	l.Machine = 4
	liveChildren(t, d, parent)
	if err := Admit(d, l, a, parent, publish); !errors.Is(err, ErrChildren) {
		t.Fatalf("resuming A with its parent's children full = %v, want ErrChildren", err)
	}
	if published {
		t.Fatal("a refused resume published its run file")
	}
	// A spawn of an external caller has no parent to count against.
	if err := Admit(d, l, a, "", publish); err != nil || !published {
		t.Fatalf("resuming an external caller's spawn = %v (published %v)", err, published)
	}
	// publish runs under the quota lock, and its error is Admit's.
	boom := errors.New("boom")
	err := Admit(d, l, a, "", func() error {
		if err := lockQuotaOnce(d); !errors.Is(err, platform.ErrLocked) {
			t.Errorf("the quota lock during publish: %v, want it held", err)
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Errorf("Admit = %v, want publish's error", err)
	}
	if err := Admit(d, l, "../x", "", publish); !errors.Is(err, store.ErrInvalidID) {
		t.Errorf("Admit of a bad id = %v, want ErrInvalidID", err)
	}
}

// lockQuotaOnce tries the quota lock once, letting it go at once when it
// was taken.
func lockQuotaOnce(d store.Dir) error {
	f, err := platform.Lock(d.QuotaLockPath())
	if err != nil {
		return err
	}
	return f.Close()
}

func TestTheRateOfAConversationIsKeptAcrossItsHosts(t *testing.T) {
	d := testDir(t)
	id := store.NewID()
	first := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	at := first
	for i := range DefaultRate {
		if err := AllowRate(d, id, DefaultRate, at); err != nil {
			t.Fatalf("spawn %d: %v", i+1, err)
		}
		at = at.Add(5 * time.Second)
	}
	// The host ended and a new one runs the conversation 50 s after its
	// first spawn: nothing of the window lived in the old host, and the
	// eleventh is refused, taking nothing.
	for range 3 {
		if err := AllowRate(d, id, DefaultRate, at); !errors.Is(err, ErrRate) || !strings.Contains(err.Error(), "the next in 10s") {
			t.Fatalf("the eleventh spawn within a minute = %v, want ErrRate", err)
		}
	}
	// Another conversation has a window of its own.
	if err := AllowRate(d, store.NewID(), DefaultRate, at); err != nil {
		t.Errorf("another conversation's first spawn: %v", err)
	}
	// A minute after the first, one more, but not two.
	at = first.Add(RateWindow)
	if err := AllowRate(d, id, DefaultRate, at); err != nil {
		t.Fatalf("a spawn a minute after the first: %v", err)
	}
	if err := AllowRate(d, id, DefaultRate, at); !errors.Is(err, ErrRate) {
		t.Fatalf("a second spawn then = %v, want ErrRate", err)
	}
	// A clock stepped back by an hour does not hold the window shut.
	if err := AllowRate(d, id, DefaultRate, at.Add(-time.Hour)); err != nil {
		t.Errorf("a spawn after the clock stepped back an hour: %v", err)
	}
	// Times that cannot be read count as none and are written anew.
	if err := os.WriteFile(d.SpawnTimesPath(id), []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := AllowRate(d, id, DefaultRate, at); err != nil {
		t.Errorf("a spawn with unreadable times: %v", err)
	}
	if ts, err := d.SpawnTimes(id); err != nil || len(ts) != 1 || !ts[0].Equal(at) {
		t.Errorf("the times written anew are %v, %v", ts, err)
	}
	if err := AllowRate(d, "../x", DefaultRate, at); !errors.Is(err, store.ErrInvalidID) {
		t.Errorf("AllowRate of a bad id = %v, want ErrInvalidID", err)
	}
}

func TestAHeldPlaceIsRefusedByTheLimitsAndWritesNothingThen(t *testing.T) {
	d := testDir(t)
	l := Limits{Depth: DefaultDepth, Children: DefaultChildren, Machine: 1, Rate: DefaultRate}
	other := newSpec(store.NewID(), t.TempDir())
	if err := Reserve(d, l, other); err != nil {
		t.Fatal(err)
	}
	if h, err := HoldPlace(d, l, newSpec(store.NewID(), t.TempDir())); !errors.Is(err, ErrMachineLimit) || h != nil {
		t.Fatalf("a hold on a full machine = %v, %v; want ErrMachineLimit", h, err)
	}
	if list, _ := d.SpawnSpecs(); len(list) != 1 || list[0].ID != other.ID {
		t.Fatalf("the specs are %+v, want only the other spawn's", list)
	}
}

func TestAHeldPlaceStaysCountedBeyondTheSpecTTLUntilItIsReleased(t *testing.T) {
	d := testDir(t)
	l := Limits{Depth: DefaultDepth, Children: DefaultChildren, Machine: 1, Rate: DefaultRate}
	placeholder := newSpec(store.NewID(), t.TempDir())
	h, err := holdPlace(d, l, placeholder, time.Now, 10*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release()
	// A checkout longer than SpecTTL: the placeholder's time is set back
	// past it, and the hold sets it to now again before a census sees it.
	past := time.Now().Add(-SpecTTL - time.Minute)
	if err := os.Chtimes(d.SpawnSpecPath(placeholder.ID), past, past); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		at, err := d.SpawnSpecTime(placeholder.ID)
		if err != nil {
			t.Fatal(err)
		}
		if time.Since(at) < SpecTTL {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the placeholder is still %v old", time.Since(at))
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := Reserve(d, l, newSpec(store.NewID(), t.TempDir())); !errors.Is(err, ErrMachineLimit) {
		t.Fatalf("a spawn beside the held place = %v, want ErrMachineLimit", err)
	}
	h.Release()
	if list, _ := d.SpawnSpecs(); len(list) != 0 {
		t.Fatalf("the released placeholder is left: %+v", list)
	}
	if err := Reserve(d, l, newSpec(store.NewID(), t.TempDir())); err != nil {
		t.Fatalf("a spawn after the release: %v", err)
	}
}

func TestTheFinalSpecTakesTheHeldPlaceWithoutAnotherAdmission(t *testing.T) {
	d := testDir(t)
	l := Limits{Depth: DefaultDepth, Children: DefaultChildren, Machine: 1, Rate: DefaultRate}
	parent := store.NewID()
	placeholder := newSpec(parent, t.TempDir())
	placeholder.Prompt = ""
	h, err := HoldPlace(d, l, placeholder)
	if err != nil {
		t.Fatal(err)
	}
	// The machine is full with the held place itself, and the final spec
	// still goes in.
	final := *placeholder
	final.Prompt = "look at the parser"
	if err := h.replace(l, &final, time.Now); err != nil {
		t.Fatalf("the final spec in the held place: %v", err)
	}
	got, err := d.ReadSpawnSpec(placeholder.ID)
	if err != nil || got.Prompt != final.Prompt {
		t.Fatalf("the spec is %+v, %v; want the final one", got, err)
	}
	if n, err := LiveChildren(d, parent); err != nil || n != 1 {
		t.Fatalf("LiveChildren = %d, %v", n, err)
	}
	if list, _ := d.SpawnSpecs(); len(list) != 1 {
		t.Fatalf("the specs are %+v, want the final one alone", list)
	}
	// A held place whose placeholder is gone, after a stall the census
	// took for a stale spec, is admitted again, and refused on a full
	// machine with nothing left behind.
	d.RemoveSpawnSpec(placeholder.ID)
	stalled, err := HoldPlace(d, l, newSpec(parent, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	d.RemoveSpawnSpec(stalled.id)
	if err := Reserve(d, l, newSpec(store.NewID(), t.TempDir())); err != nil {
		t.Fatal(err)
	}
	again := newSpec(parent, t.TempDir())
	again.ID = stalled.id
	if err := stalled.replace(l, again, time.Now); !errors.Is(err, ErrMachineLimit) {
		t.Fatalf("the final spec of a lost place on a full machine = %v, want ErrMachineLimit", err)
	}
	if _, err := d.SpawnSpecTime(stalled.id); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the refused final spec is there: %v", err)
	}
}
